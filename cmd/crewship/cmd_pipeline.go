package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/pipeline"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// pipelineCmd groups all routine commands. Routines are workspace-
// scoped declarative DSL workflows authored once (preferably by a
// smart model like Opus) and executed many times by the cheaper
// runtime tier. See ROUTINES.md for the design.
//
// CLI shape mirrors `approvals`, `mission`, and similar workspace
// resources: list / get / run / dry-run / delete + a save subcommand
// that round-trips the test_run gate before the row hits the DB.
var pipelineCmd = &cobra.Command{
	Use:     "routine",
	Aliases: []string{"pipeline"},
	Short:   "Manage workspace routines (declarative DSL workflows; alias: pipeline)",
	Long: `Routines are AI-authored, workspace-scoped recipes that any crew can
invoke. Each routine has a slug, a JSON DSL definition, and a record
of who authored it (which crew, which agent). When you invoke a
routine, the executor runs it in the AUTHOR crew's context — you
reuse the author's persona + credentials without seeing them.

The "pipeline" alias is preserved for back-compat: every "crewship
routine X" invocation also works as "crewship pipeline X". Internal
identifiers (table, package, route paths) remain "pipeline"; only
the user-facing label is Routine.

Examples:
  crewship routine list
  crewship routine get email-fetch-summarize
  crewship routine save --name "email-fetch" --description "..." --definition routine.json --author-crew crew_a
  crewship routine run email-fetch-summarize --inputs '{"since":"yesterday"}'
  crewship routine dry-run email-fetch-summarize --inputs '{"since":"yesterday"}'
  crewship routine delete email-fetch-summarize
  crewship routine runs email-fetch-summarize --limit 20
  crewship routine versions email-fetch-summarize
  crewship routine rollback email-fetch-summarize --to 3
  crewship routine export email-fetch-summarize > bundle.json
  crewship routine import < bundle.json
  crewship routine cancel <run_id>
  crewship routine list --status proposed
  crewship routine approve <slug>
  crewship routine disable <slug>

Subcommand status:
  list       GET    /api/v1/workspaces/{ws}/pipelines
  approve    POST   /api/v1/workspaces/{ws}/pipelines/{slug}/approve  (MANAGER+)
  reject     POST   /api/v1/workspaces/{ws}/pipelines/{slug}/reject   (MANAGER+)
  disable    POST   /api/v1/workspaces/{ws}/pipelines/{slug}/disable  (OWNER/ADMIN)
  enable     POST   /api/v1/workspaces/{ws}/pipelines/{slug}/enable   (OWNER/ADMIN)
  get        GET    /api/v1/workspaces/{ws}/pipelines/{slug}
  run        POST   /api/v1/workspaces/{ws}/pipelines/{slug}/run
  dry-run    POST   /api/v1/workspaces/{ws}/pipelines/{slug}/dry_run
  save       POST   /api/v1/workspaces/{ws}/pipelines/save
  delete     DELETE /api/v1/workspaces/{ws}/pipelines/{slug}
  runs       GET    /api/v1/workspaces/{ws}/pipelines/{slug}/runs (journal-backed)
  versions   GET    /api/v1/workspaces/{ws}/pipelines/{slug}/versions
  rollback   POST   /api/v1/workspaces/{ws}/pipelines/{slug}/rollback
  export     GET    /api/v1/workspaces/{ws}/pipelines/{slug}/export
  import     POST   /api/v1/workspaces/{ws}/pipelines/import
  cancel     POST   /api/v1/workspaces/{ws}/pipelines/runs/{run_id}/cancel
`,
}

// pipelineRowJSON mirrors the routine response shape from the API
// handler. We don't share the type to keep the CLI build light;
// adding fields server-side requires updating both sites, which is
// the price of stable wire shape contracts.
type pipelineRowJSON struct {
	ID                   string  `json:"id" yaml:"id"`
	Slug                 string  `json:"slug" yaml:"slug"`
	Name                 string  `json:"name" yaml:"name"`
	Description          string  `json:"description" yaml:"description"`
	DSLVersion           string  `json:"dsl_version" yaml:"dsl_version"`
	DefinitionHash       string  `json:"definition_hash" yaml:"definition_hash"`
	Ephemeral            bool    `json:"ephemeral" yaml:"ephemeral"`
	WorkspaceVisible     bool    `json:"workspace_visible" yaml:"workspace_visible"`
	InvocationCount      int     `json:"invocation_count" yaml:"invocation_count"`
	LastInvokedAt        *string `json:"last_invoked_at" yaml:"last_invoked_at"`
	LastInvocationStatus string  `json:"last_invocation_status" yaml:"last_invocation_status"`
	AuthorCrewID         string  `json:"author_crew_id" yaml:"author_crew_id"`
	AuthorAgentID        string  `json:"author_agent_id" yaml:"author_agent_id"`
	AuthorUserID         string  `json:"author_user_id" yaml:"author_user_id"`
	AuthoredVia          string  `json:"authored_via" yaml:"authored_via"`
	// FolderID is the routine folder it is filed in (`routine folders`); list only.
	FolderID             string   `json:"folder_id,omitempty" yaml:"folder_id,omitempty"`
	Status               string   `json:"status" yaml:"status"`
	CreatedAt            string   `json:"created_at" yaml:"created_at"`
	UpdatedAt            string   `json:"updated_at" yaml:"updated_at"`
	IntegrationsRequired []string `json:"integrations_required,omitempty" yaml:"integrations_required,omitempty"`
	// cli.RawJSON, not json.RawMessage: the DSL document is the whole point of
	// `routine get`, and a bare json.RawMessage IS a []byte, which yaml.v3
	// renders as a sequence of byte integers — `definition:` came out as
	// hundreds of lines reading `- 123`, `- 34`, exit 0, on the invocation
	// docs/cli/routine.mdx advertises. cli.RawJSON is the same bytes plus a
	// MarshalYAML that hands the encoder the document's SHAPE; `-f json` still
	// gets the server's bytes back verbatim.
	Definition cli.RawJSON `json:"definition,omitempty" yaml:"definition,omitempty"`
	// Trigger reports what B8 atomic authoring (#2359) created alongside the
	// routine — nil when the save didn't request one (a plain save, or a
	// re-save of a routine whose trigger was created separately).
	Trigger *pipelineTriggerJSON `json:"trigger,omitempty" yaml:"trigger,omitempty"`
	// Draft is the unpublished revision pending for this slug (#3832), with
	// the latest Test result of exactly its definition. Run never uses it.
	Draft *pipelineDraftJSON `json:"draft,omitempty" yaml:"draft,omitempty"`
	// Files and Manifest are detail-only server documents (what the routine
	// runs, and its derived capability blast radius). Kept raw: this build
	// renders neither, and the machine formats pass the server's response
	// through untouched anyway (server_document.go).
	Files    cli.RawJSON `json:"files,omitempty" yaml:"files,omitempty"`
	Manifest cli.RawJSON `json:"manifest,omitempty" yaml:"manifest,omitempty"`
}

// pipelineDraftJSON mirrors internal/api's pipelineDraftRef.
type pipelineDraftJSON struct {
	ID         string                 `json:"id" yaml:"id"`
	Revision   int                    `json:"revision" yaml:"revision"`
	UpdatedAt  string                 `json:"updated_at" yaml:"updated_at"`
	UpdatedBy  string                 `json:"updated_by" yaml:"updated_by"`
	TestResult *routineTestResultJSON `json:"test_result,omitempty" yaml:"test_result,omitempty"`
}

// routineTestResultJSON mirrors pipeline.TestResult: the latest Test run of
// one exact definition (by hash).
type routineTestResultJSON struct {
	Passed   bool   `json:"passed" yaml:"passed"`
	Status   string `json:"status" yaml:"status"`
	TestedAt string `json:"tested_at" yaml:"tested_at"`
	TestedBy string `json:"tested_by,omitempty" yaml:"tested_by,omitempty"`
}

// routineTestedLabel is the TESTED cell / hint for one definition: PASSED,
// FAILED (with how the run ended when that says more), or "untested".
func routineTestedLabel(r *routineTestResultJSON) string {
	if r == nil {
		return "untested"
	}
	if r.Passed {
		return "PASSED"
	}
	// A failed test says how it ended (failed, timeout, cancelled …).
	if r.Status != "" && !strings.EqualFold(r.Status, "failed") {
		return "FAILED (" + r.Status + ")"
	}
	return "FAILED"
}

// routineDraftLine is the human `Draft:` value of `routine get`.
func routineDraftLine(d *pipelineDraftJSON) string {
	line := fmt.Sprintf("DRAFT r%d, updated %s", d.Revision, d.UpdatedAt)
	if d.UpdatedBy != "" {
		line += " by " + d.UpdatedBy
	}
	if d.TestResult != nil {
		line += " · TESTED " + routineTestedLabel(d.TestResult) + " at " + d.TestResult.TestedAt
	} else {
		line += " · untested"
	}
	return line + " (run uses the published version)"
}

// pipelineTriggerJSON mirrors internal/api's triggerResponse — the trigger
// fragment on a routine save response (B8, #2359).
type pipelineTriggerJSON struct {
	Kind             string `json:"kind" yaml:"kind"`
	ScheduleID       string `json:"schedule_id,omitempty" yaml:"schedule_id,omitempty"`
	CronExpr         string `json:"cron_expr,omitempty" yaml:"cron_expr,omitempty"`
	Timezone         string `json:"timezone,omitempty" yaml:"timezone,omitempty"`
	Enabled          bool   `json:"enabled,omitempty" yaml:"enabled,omitempty"`
	FirstFireAt      string `json:"first_fire_at,omitempty" yaml:"first_fire_at,omitempty"`
	ApprovalRequired bool   `json:"approval_required,omitempty" yaml:"approval_required,omitempty"`
}

var pipelineListCmd = &cobra.Command{
	Use:   "list",
	Short: "List workspace routines (sorted by usage)",
	RunE: func(cmd *cobra.Command, _ []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		client := newAPIClient()
		ws := client.GetWorkspaceID()
		path := fmt.Sprintf("/api/v1/workspaces/%s/pipelines", ws)
		if order, _ := cmd.Flags().GetString("order"); order != "" {
			path += "?order=" + order
		}
		if tag, _ := cmd.Flags().GetString("tag"); tag != "" {
			sep := "?"
			if strings.Contains(path, "?") {
				sep = "&"
			}
			path += sep + "tag=" + url.QueryEscape(tag)
		}
		if status, _ := cmd.Flags().GetString("status"); status != "" {
			sep := "?"
			if strings.Contains(path, "?") {
				sep = "&"
			}
			path += sep + "status=" + url.QueryEscape(status)
		}
		if search, _ := cmd.Flags().GetString("search"); strings.TrimSpace(search) != "" {
			sep := "?"
			if strings.Contains(path, "?") {
				sep = "&"
			}
			path += sep + "q=" + url.QueryEscape(search)
		}
		resp, err := client.Get(path)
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
		// Preserve server fields and the legacy CLI's explicit empty keys;
		// the human table below truncates descriptions and drops fields.
		// Re-encoding the typed struct would lose new server fields (#4508).
		f := newFormatter()
		if !f.RoutesToHuman() {
			docs, err := serverRows(raw)
			if err != nil {
				return err
			}
			for i := range docs {
				docs[i], err = routineLegacyKeys(docs[i])
				if err != nil {
					return err
				}
			}
			return f.Machine(docs)
		}
		var rows []pipelineRowJSON
		if err := json.Unmarshal(raw, &rows); err != nil {
			return fmt.Errorf("decode response: %w", err)
		}
		if len(rows) == 0 {
			fmt.Println("No routines registered yet.")
			fmt.Println("Save one via: crewship routine save --name … --definition file.json --author-crew <crew-slug-or-id>")
			return nil
		}
		// AUTHOR CREW is a human column and used to print the raw crew cuid,
		// which is the one value nothing else in the CLI accepts — every
		// crew-taking flag wants the slug. Resolved only for the human table:
		// the machine formats above pass the API rows through untouched, and
		// the id is the right thing there.
		slugs := fetchWorkspaceSlugs(client)
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "SLUG\tSTATUS\tINVOC\tLAST STATUS\tAUTHOR CREW\tDESCRIPTION")
		for _, p := range rows {
			desc := p.Description
			if len(desc) > 60 {
				desc = desc[:57] + "..."
			}
			lastStatus := p.LastInvocationStatus
			if lastStatus == "" {
				lastStatus = "—"
			}
			authorCrew := slugs.crew(p.AuthorCrewID)
			if authorCrew == "" {
				authorCrew = "—"
			}
			govStatus := p.Status
			if govStatus == "" {
				govStatus = "active"
			}
			fmt.Fprintf(w, "%s\t%s\t%d\t%s\t%s\t%s\n", p.Slug, govStatus, p.InvocationCount, lastStatus, authorCrew, desc)
		}
		return w.Flush()
	},
}

var pipelineGetCmd = &cobra.Command{
	Use:   "get <slug>",
	Short: "Show full routine detail including DSL definition",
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
		resp, err := client.Get(fmt.Sprintf("/api/v1/workspaces/%s/pipelines/%s", ws, args[0]))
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
		var p pipelineRowJSON
		if err := json.Unmarshal(raw, &p); err != nil {
			return fmt.Errorf("decode response: %w", err)
		}

		// This command used to own a LOCAL --format flag (human | json) that
		// stole the global `-f` shorthand. It therefore accepted `-f json`,
		// which is why it looked healthy, and rejected `-f yaml` / `-f ndjson`
		// outright — the global flag advertises five formats and this command
		// implemented two. Routing through the shared formatter gives all of
		// them; `--format human` still lands in AutoHuman's default branch, so
		// the value the old flag documented keeps working.
		var flush tabFlush
		// Machine formats get the server's document (draft, files, manifest,
		// behavior and whatever comes next), not this struct (#4508).
		machineDoc, err := routineLegacyKeys(raw)
		if err != nil {
			return err
		}
		if err := resolvedFormatter(cmd).AutoHuman(machineDoc, func() {
			// Same as `routine list`: the human rows name the crew and agent
			// by slug, the machine document keeps the ids.
			slugs := fetchWorkspaceSlugs(client)
			// Pretty-print: human header on top, full DSL JSON below.
			// Tabwriter for the header keeps the layout aligned even when
			// fields wrap.
			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintf(w, "Slug:\t%s\n", p.Slug)
			fmt.Fprintf(w, "Name:\t%s\n", p.Name)
			fmt.Fprintf(w, "Description:\t%s\n", p.Description)
			fmt.Fprintf(w, "DSL version:\t%s\n", p.DSLVersion)
			fmt.Fprintf(w, "Author crew:\t%s\n", slugs.crew(p.AuthorCrewID))
			fmt.Fprintf(w, "Author agent:\t%s\n", slugs.agent(p.AuthorAgentID))
			fmt.Fprintf(w, "Authored via:\t%s\n", p.AuthoredVia)
			govStatus := p.Status
			if govStatus == "" {
				govStatus = "active"
			}
			fmt.Fprintf(w, "Status:\t%s\n", govStatus)
			if p.Draft != nil {
				fmt.Fprintf(w, "Draft:\t%s\n", routineDraftLine(p.Draft))
			}
			if len(p.IntegrationsRequired) > 0 {
				// Enforced at run time: a run is blocked when the author crew
				// hasn't connected one of these (422 + missing_integrations).
				fmt.Fprintf(w, "Integrations:\t%s\n", strings.Join(p.IntegrationsRequired, ", "))
			}
			fmt.Fprintf(w, "Invocations:\t%d\n", p.InvocationCount)
			if p.LastInvokedAt != nil && *p.LastInvokedAt != "" {
				fmt.Fprintf(w, "Last invoked:\t%s (status=%s)\n", *p.LastInvokedAt, p.LastInvocationStatus)
			}
			fmt.Fprintf(w, "Created:\t%s\n", p.CreatedAt)
			fmt.Fprintf(w, "Updated:\t%s\n", p.UpdatedAt)
			flush.of(w)
			fmt.Println("\nDefinition:")
			var pretty bytes.Buffer
			if err := json.Indent(&pretty, p.Definition, "  ", "  "); err != nil {
				fmt.Println(string(p.Definition))
			} else {
				fmt.Println("  " + pretty.String())
			}
		}); err != nil {
			return err
		}
		return flush.err
	},
}

var pipelineSaveCmd = &cobra.Command{
	Use:   "save",
	Short: "Save a new routine from a JSON or YAML DSL file",
	Long: `Save a routine by uploading a DSL file. The server validates the
DSL on save — it is parsed, schema-validated, and cycle-checked before
the row lands in the registry. There is no separate "test run" step:
you cannot run an agent dry (its scripts have real side effects), so a
real run is reserved for the first live invocation (crewship routine run).

The DSL file should be a JSON or YAML document matching the format
described in ROUTINES.md (top-level: name, description, inputs, steps).
YAML input (sniffed from content, not the file extension) is converted to
canonical JSON before it's sent — useful for comments and a real multiline
agent_run prompt instead of a JSON-escaped one.

You also need to supply --author-crew so the runtime knows which
crew owns the routine. The agent_slug references inside the DSL
are resolved against THIS crew, not the caller's crew (cross-crew
reuse contract).

--author-agent names the agent the routine ACTS AS. It is not a
credit line: every 'crewship' step dispatches under that agent's
identity, and the issue.comment verb has no other source for one —
a comment needs an author it can name. A routine containing an
issue.comment step is refused at save unless --author-agent is set,
because without it every run of that step would fail. The agent must
belong to --author-crew.`,
	RunE: func(cmd *cobra.Command, _ []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		definitionPath, _ := cmd.Flags().GetString("definition")
		name, _ := cmd.Flags().GetString("name")
		description, _ := cmd.Flags().GetString("description")
		authorCrew, _ := cmd.Flags().GetString("author-crew")
		authorAgent, _ := cmd.Flags().GetString("author-agent")
		sampleInputsRaw, _ := cmd.Flags().GetString("sample-inputs")
		changeSummary, _ := cmd.Flags().GetString("change-summary")
		cronExpr, _ := cmd.Flags().GetString("cron")
		timezone, _ := cmd.Flags().GetString("timezone")
		catchupPolicy, _ := cmd.Flags().GetString("catchup-policy")
		maxConsecutiveFailures, _ := cmd.Flags().GetInt("max-consecutive-failures")
		triggerManual, _ := cmd.Flags().GetBool("trigger-manual")
		draft, _ := cmd.Flags().GetBool("draft")
		triggerInputPairs, _ := cmd.Flags().GetStringArray("trigger-inputs")

		if definitionPath == "" {
			return fmt.Errorf("--definition <path> required")
		}
		if name == "" {
			return fmt.Errorf("--name required")
		}
		if authorCrew == "" {
			return fmt.Errorf("--author-crew required (the crew that owns this routine)")
		}
		if cronExpr != "" && triggerManual {
			return fmt.Errorf("--cron and --trigger-manual are mutually exclusive")
		}
		if draft && cronExpr == "" {
			return fmt.Errorf("--draft requires --cron (there is nothing to hold back activating otherwise)")
		}
		if len(triggerInputPairs) > 0 && cronExpr == "" {
			return fmt.Errorf("--trigger-inputs requires --cron (the preset belongs to the schedule the save creates)")
		}
		// The preset the schedule fires with. Parsed before any request so a
		// malformed pair is a usage error, not a half-done save. Values that
		// parse as JSON keep their type (count=3 is a number); quote to
		// force text (who='"3"').
		triggerInputs, err := parseKeyValues(triggerInputPairs, "--trigger-inputs")
		if err != nil {
			return err
		}

		definitionRaw, err := os.ReadFile(definitionPath)
		if err != nil {
			return fmt.Errorf("read definition file: %w", err)
		}
		// #1423 item 2: accept YAML as well as JSON for --definition — the
		// same content-sniffing conversion `routine validate` uses. JSON
		// input passes through unchanged; the server, test_run, and the
		// saved `definition` column always see canonical JSON either way.
		definitionRaw, err = pipeline.ToCanonicalJSON(definitionRaw)
		if err != nil {
			return fmt.Errorf("parse --definition: %w", err)
		}

		var sampleInputs map[string]any
		if sampleInputsRaw != "" {
			if err := json.Unmarshal([]byte(sampleInputsRaw), &sampleInputs); err != nil {
				return fmt.Errorf("parse --sample-inputs JSON: %w", err)
			}
		}

		client := newAPIClient()
		ws := client.GetWorkspaceID()

		// The save endpoints bind author_crew_id by ID only — a raw slug 403s
		// with a misleading "crew does not belong to this workspace" (#997).
		// Resolve like every other crew-taking flag.
		authorCrewID, err := resolveCrewID(client, authorCrew)
		if err != nil {
			return fmt.Errorf("resolve --author-crew: %w", err)
		}

		// --author-agent names the agent the routine ACTS AS, and the save
		// endpoint binds it by ID for the same reason author_crew_id is bound
		// by ID: a slug on the wire is rejected as "not an agent in this
		// routine's author crew". Resolve it here, the way every other
		// agent-taking flag does.
		//
		// Until this was wired the flag was read and discarded (`_ =
		// authorAgent`) — so every CLI-authored routine saved with
		// author_agent_id = "", and the `crewship` step's issue.comment verb,
		// whose acting agent is injected from exactly that column, failed at
		// RUN time with "400: agent_id is required". A documented flag that
		// does nothing is worse than an absent one; it now does what it says.
		var authorAgentID string
		if authorAgent != "" {
			authorAgentID, err = resolveAgentID(client, authorAgent)
			if err != nil {
				return fmt.Errorf("resolve --author-agent: %w", err)
			}
		}

		// Save clears its test-gate via an HMAC save_token (the server no
		// longer trusts a body "it passed" claim), so the CLI mirrors the UI:
		// dry-run-validate the draft via /test_run first, then pass the returned
		// token to /save. test_run parses + Validates + checks integration /
		// resource preconditions and dry-runs the DSL (no agent invocation —
		// you cannot run an agent "dry"); on pass it mints a token bound to
		// (workspace, definition_hash, this user). The internal
		// /api/v1/internal/pipelines/save route is internalAuth (sidecar only);
		// a user CLI token always 403s there (issue #654), so we never touch it.
		formatter := resolvedFormatter(cmd)
		if formatter.RoutesToHuman() {
			fmt.Println("Validating routine (server-side dry-run)...")
		}
		testBody := map[string]any{
			"definition":     json.RawMessage(definitionRaw),
			"author_crew_id": authorCrewID,
			"sample_inputs":  sampleInputs,
		}
		testResp, err := client.Post(fmt.Sprintf("/api/v1/workspaces/%s/pipelines/test_run", ws), testBody)
		if err != nil {
			return err
		}
		defer testResp.Body.Close()
		if err := cli.CheckError(testResp); err != nil {
			return err
		}
		var testResult struct {
			Status    string `json:"status" yaml:"status"`
			SaveToken string `json:"save_token" yaml:"save_token"`
			Error     string `json:"error_message" yaml:"error_message"`
		}
		if err := json.NewDecoder(testResp.Body).Decode(&testResult); err != nil {
			return fmt.Errorf("decode test_run response: %w", err)
		}
		if testResult.Status != "DRY_RUN_OK" && testResult.Status != "COMPLETED" {
			return fmt.Errorf("routine failed validation (status=%s): %s", testResult.Status, testResult.Error)
		}

		if formatter.RoutesToHuman() {
			fmt.Println("Saving routine...")
		}
		saveBody := map[string]any{
			"slug":           slugifyName(name),
			"name":           name,
			"definition":     json.RawMessage(definitionRaw),
			"author_crew_id": authorCrewID,
		}
		// Omission is PATCH-like: a re-save keeps the stored description.
		// Sending an empty string remains the explicit way to clear it.
		if cmd.Flags().Changed("description") {
			saveBody["description"] = description
		}
		if authorAgentID != "" {
			saveBody["author_agent_id"] = authorAgentID
		}
		if changeSummary != "" {
			saveBody["change_summary"] = changeSummary
		}
		// Forward the proof token when the server minted one. A server without
		// a signing secret returns none; the save then relies on the server-side
		// test-gate (an OWNER/ADMIN caller can bypass it via the save handler's
		// skip_test_gate body field — there is no CLI flag for it).
		if testResult.SaveToken != "" {
			saveBody["save_token"] = testResult.SaveToken
		}
		// B8 (#2359): the trigger is created in the SAME transaction as the
		// routine above — either everything commits, or nothing does.
		switch {
		case cronExpr != "":
			trigger := map[string]any{"kind": "schedule", "cron": cronExpr}
			if timezone != "" {
				trigger["timezone"] = timezone
			}
			if catchupPolicy != "" {
				trigger["catchup_policy"] = catchupPolicy
			}
			if maxConsecutiveFailures > 0 {
				trigger["max_consecutive_failures"] = maxConsecutiveFailures
			}
			// trigger.inputs is also the escape hatch the 409
			// schedule_conflict hint names: a recipe change that a plan's
			// stored preset can no longer satisfy lands only when the same
			// save carries the repaired preset (the plan is upserted before
			// the preset gate runs, internal/pipeline/store.go).
			if len(triggerInputs) > 0 {
				trigger["inputs"] = triggerInputs
			}
			saveBody["trigger"] = trigger
			if draft {
				saveBody["activation"] = "draft"
			}
		case triggerManual:
			saveBody["trigger"] = map[string]any{"kind": "manual"}
		}
		saveResp, err := client.Post(fmt.Sprintf("/api/v1/workspaces/%s/pipelines/save", ws), saveBody)
		if err != nil {
			return err
		}
		defer saveResp.Body.Close()
		if err := cli.CheckError(saveResp); err != nil {
			// The schedule preset gate (#2495) answers 409 with a `hint`
			// naming the way out. Relay it, and name the CLI spelling of
			// that way out — the flag pair below is the only door.
			var apiErr *cli.APIError
			if errors.As(err, &apiErr) && apiErr.Extensions["schedule_conflict"] != nil {
				hint, _ := apiErr.Extensions["hint"].(string)
				return fmt.Errorf("%w\n  %s\n  From the CLI: re-run this save with --cron <expr> --trigger-inputs key=value (repeatable) so the plan's preset moves with the recipe", err, hint)
			}
			return err
		}
		var saved pipelineRowJSON
		if err := json.NewDecoder(saveResp.Body).Decode(&saved); err != nil {
			return fmt.Errorf("decode save response: %w", err)
		}
		// Guard against unexpectedly short hash so a server change
		// (or a future migration that stores hashes differently)
		// doesn't crash the CLI with a slice-out-of-range panic.
		shortHash := saved.DefinitionHash
		if len(shortHash) > 12 {
			shortHash = shortHash[:12]
		}
		return formatter.AutoHuman(saved, func() {
			fmt.Printf("Saved routine %s (id=%s, hash=%s)\n", saved.Slug, saved.ID, shortHash)
			// B8 (#2359): name the trigger's first fire time, or the fact that
			// there isn't one, right where the save is reported — the same
			// thing the agent's save_routine final message states.
			switch t := saved.Trigger; {
			case t == nil:
				// No trigger was requested on this save.
			case t.Kind == "manual":
				fmt.Println("Trigger: none (manual only)")
			case t.ApprovalRequired:
				fmt.Printf("Trigger: schedule %s — DISABLED, awaiting MANAGER approval (first run would be %s)\n",
					t.CronExpr, t.FirstFireAt)
				fmt.Println("One approval item is now in the workspace inbox: crewship routine schedules activate " + t.ScheduleID)
			default:
				fmt.Printf("Trigger: schedule %s — first run %s\n", t.CronExpr, t.FirstFireAt)
			}
			fmt.Printf("Invoke with: crewship routine run %s\n", saved.Slug)
		})
	},
}

const longRoutineHint = "For long runs use --async --wait --idempotency-key <unique-key>. The wait timeout stops polling and leaves the run active."

func routineStartUnconfirmed(err error, async bool, key string) error {
	message := "The routine may still be running."
	if !async {
		message = "Disconnecting before a human wait can cancel a synchronous run. Completed steps may still have taken effect."
		if errors.Is(err, context.DeadlineExceeded) {
			message = fmt.Sprintf("The synchronous request timed out after %s. %s", evalRunTimeout, message)
		}
	}
	message += " Please check the run history before starting again."
	if key != "" {
		message += " Within the deduplication window, retry with the same idempotency key and inputs using --idempotency-key " + shellArg(key) + "."
	}
	return fmt.Errorf("%w\n%s %s", err, message, longRoutineHint)
}

func routineCancelled(reason string) error {
	if strings.TrimSpace(reason) == "" {
		return errors.New("routine run cancelled. Check the run history for completed steps")
	}
	return fmt.Errorf("routine run cancelled: %s", reason)
}

var pipelineRunCmd = &cobra.Command{
	Use:   "run <slug>",
	Short: "Invoke a saved routine against the live execution tier",
	Long:  "Invoke a saved routine. The synchronous request lasts up to ten minutes. Disconnecting before a human wait can cancel the run. " + longRoutineHint,
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		inputsRaw, _ := cmd.Flags().GetString("inputs")
		invokingCrew, _ := cmd.Flags().GetString("invoking-crew")
		_ = invokingCrew // header is sidecar-side; CLI flag accepted but
		// not threaded through client.Do until the client gains
		// per-call header support — Phase 1.5 polish.

		// Inputs default to {} when caller doesn't pass any.
		inputs := map[string]any{}
		if inputsRaw != "" {
			if err := json.Unmarshal([]byte(inputsRaw), &inputs); err != nil {
				return fmt.Errorf("parse --inputs JSON: %w", err)
			}
		}

		tierOverride, _ := cmd.Flags().GetString("tier-override")
		tags, _ := cmd.Flags().GetStringSlice("tag")
		metadataRaw, _ := cmd.Flags().GetString("metadata")
		batchFile, _ := cmd.Flags().GetString("batch")
		version, _ := cmd.Flags().GetInt("version")
		pinnedVersion, _ := cmd.Flags().GetInt("pinned-version")
		expectedHash, _ := cmd.Flags().GetString("expected-hash")
		if cmd.Flags().Changed("version") && cmd.Flags().Changed("pinned-version") {
			return fmt.Errorf("use either --version or --pinned-version, not both")
		}
		if batchFile != "" && (cmd.Flags().Changed("version") || cmd.Flags().Changed("pinned-version") || expectedHash != "") {
			return fmt.Errorf("--version and --expected-hash are not supported with --batch")
		}
		client := newAPIClient()
		ws := client.GetWorkspaceID()

		// --batch: read a JSONL (one inputs object per line) or JSON-array
		// file and fan out N runs of this routine via run_batch. Each run
		// is tagged batch:<id> for retrieval.
		if batchFile != "" {
			items, err := readBatchItems(batchFile, tags, metadataRaw)
			if err != nil {
				return err
			}
			batchBody := map[string]any{"items": items}
			if tierOverride != "" {
				batchBody["tier_override"] = tierOverride
			}
			resp, err := client.WithTimeout(evalRunTimeout).Do("POST", fmt.Sprintf("/api/v1/workspaces/%s/pipelines/%s/run_batch", ws, args[0]), batchBody)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			if err := cli.CheckError(resp); err != nil {
				return err
			}
			var br struct {
				BatchID string `json:"batch_id" yaml:"batch_id"`
				Count   int    `json:"count" yaml:"count"`
				Results []struct {
					Index  int    `json:"index" yaml:"index"`
					RunID  string `json:"run_id" yaml:"run_id"`
					Status string `json:"status" yaml:"status"`
					Error  string `json:"error" yaml:"error"`
					// Set for a run that waits for a person (status WAITING).
					WaitpointToken string `json:"waitpoint_token,omitempty" yaml:"waitpoint_token,omitempty"`
					CurrentStep    string `json:"current_step,omitempty" yaml:"current_step,omitempty"`
				} `json:"results" yaml:"results"`
			}
			if err := json.NewDecoder(resp.Body).Decode(&br); err != nil {
				return fmt.Errorf("decode batch response: %w", err)
			}
			ok, waiting := 0, 0
			for _, r := range br.Results {
				switch {
				case r.Error != "":
				case r.Status == "WAITING":
					waiting++
				default:
					ok++
				}
			}
			return resolvedFormatter(cmd).AutoHuman(br, func() {
				note := ""
				if waiting > 0 {
					note = fmt.Sprintf(", %d waiting for a decision", waiting)
				}
				fmt.Printf("Batch %s: %d runs (%d ok%s). Retrieve with: crewship routine records %s --tag batch:%s\n", br.BatchID, br.Count, ok, note, args[0], br.BatchID)
			})
		}
		runBody := map[string]any{"inputs": inputs}
		if tierOverride != "" {
			runBody["tier_override"] = tierOverride
		}
		if len(tags) > 0 {
			runBody["tags"] = tags
		}
		if metadataRaw != "" {
			var metadata map[string]any
			if err := json.Unmarshal([]byte(metadataRaw), &metadata); err != nil {
				return fmt.Errorf("parse --metadata JSON: %w", err)
			}
			runBody["metadata"] = metadata
		}
		// Deferred-dispatch options: any of these parks the trigger in
		// pending_runs (server returns SCHEDULED) instead of running now.
		if v, _ := cmd.Flags().GetInt("delay"); v > 0 {
			runBody["delay_seconds"] = v
		}
		if v, _ := cmd.Flags().GetInt("ttl"); v > 0 {
			runBody["ttl_seconds"] = v
		}
		if v, _ := cmd.Flags().GetString("debounce-key"); v != "" {
			runBody["debounce_key"] = v
		}
		if v, _ := cmd.Flags().GetInt("debounce-window"); v > 0 {
			runBody["debounce_window_seconds"] = v
		}
		if v, _ := cmd.Flags().GetInt("debounce-max"); v > 0 {
			runBody["debounce_max_seconds"] = v
		}
		if v, _ := cmd.Flags().GetInt("priority"); v != 0 {
			runBody["priority"] = v
		}
		// A full concurrency slot queues an immediate start by default
		// (#3025); --reject-if-busy asks for the 429 refusal instead.
		if v, _ := cmd.Flags().GetBool("reject-if-busy"); v {
			runBody["queue_if_busy"] = false
		}
		// One-time start (#2460/#2501): fire_at parks the trigger like
		// --delay does, but at an absolute instant, pinned to the archive
		// that passed preflight — so the run that fires later is the recipe
		// the caller pressed Run on, not whatever HEAD became meanwhile.
		// pinned_version runs an archived recipe NOW (immediate or fire_at;
		// the server refuses it with delay/debounce). Both are validated
		// server-side; a bad value comes back as its 400/404 verbatim.
		if v, _ := cmd.Flags().GetString("fire-at"); v != "" {
			runBody["fire_at"] = v
		}
		if cmd.Flags().Changed("version") {
			runBody["pinned_version"] = version
		} else if cmd.Flags().Changed("pinned-version") {
			runBody["pinned_version"] = pinnedVersion
		}
		if expectedHash != "" {
			runBody["expected_definition_hash"] = expectedHash
		}
		// Idempotency: the key rides the standard Idempotency-Key header
		// (same contract as webhook dispatch); the TTL bounds the dedupe
		// window server-side. A duplicate key within the window returns
		// the ORIGINAL run with status DEDUPED instead of executing again.
		runClient := client.WithTimeout(evalRunTimeout).WithoutPostReplay()
		key, _ := cmd.Flags().GetString("idempotency-key")
		if runBody["debounce_key"] == nil {
			key = newCLIIdempotencyKey(key)
		}
		if key != "" {
			runClient = runClient.WithHeader("Idempotency-Key", key)
			if ttl, _ := cmd.Flags().GetInt("idempotency-ttl"); ttl > 0 {
				runBody["idempotency_key_ttl_seconds"] = ttl
			}
		}
		// --async: `Prefer: respond-async` makes the server answer 202
		// {run_id, status: IN_PROGRESS} as soon as the run row is durable,
		// instead of holding the connection for the whole run. The receipt
		// is what Inbox Retry and slash runs use; --wait can follow it.
		async, _ := cmd.Flags().GetBool("async")
		if async {
			runClient = runClient.WithHeader("Prefer", "respond-async")
		}
		immediate := runBody["fire_at"] == nil && runBody["delay_seconds"] == nil && runBody["debounce_key"] == nil
		if immediate && !async && resolvedFormatter(cmd).RoutesToHuman() && term.IsTerminal(int(os.Stderr.Fd())) {
			fmt.Fprintln(os.Stderr, "This synchronous request can cancel the run if it disconnects before approval or exceeds ten minutes.", longRoutineHint)
		}
		resp, err := runClient.Do("POST", fmt.Sprintf("/api/v1/workspaces/%s/pipelines/%s/run", ws, args[0]), runBody)
		unconfirmed := func(cause error) error {
			if !immediate {
				return unconfirmedStart("Routine start", "--idempotency-key", key, resp, cause)
			}
			return routineStartUnconfirmed(startReceiptError("Routine start", resp, cause), async, key)
		}
		if err != nil || uncertainStartResponse(resp) {
			if resp != nil {
				resp.Body.Close()
			}
			return unconfirmed(err)
		}
		defer resp.Body.Close()
		// Convert "routine not found" 404s into actionable
		// suggestions. Listing the workspace's routines costs
		// one extra round-trip but only on the slow / failing
		// path, which is exactly when the user wants help.
		if err := cli.CheckError(resp); err != nil {
			// Only a 404 about the ROUTINE gets the did-you-mean treatment —
			// the two strings the handler emits for a missing slug. The same
			// status also answers "recipe version not found" for
			// --pinned-version, and rewriting that into a slug hint would
			// suggest the very slug the caller typed.
			var apiErr *cli.APIError
			if errors.As(err, &apiErr) && apiErr.Status == http.StatusForbidden && resolvedFormat(cmd) == "table" {
				return fmt.Errorf("%w\nCheck your account and workspace. You need permission to run routines.", err)
			}
			if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound &&
				(apiErr.Detail == "pipeline not found" || apiErr.Detail == "routine not found") {
				if hint := suggestSimilarRoutineSlugs(client, ws, args[0]); hint != "" {
					return cli.NotFoundf("routine %q not found — %s", args[0], hint)
				}
			}
			return err
		}
		// Pretty-print run result. Status colour is best done by the
		// terminal user, not us — we just label COMPLETED / FAILED
		// / DRY_RUN_OK + show output + show step outputs map.
		var result struct {
			ChatID         string            `json:"chat_id,omitempty" yaml:"chat_id,omitempty"`
			Restricted     bool              `json:"restricted,omitempty" yaml:"restricted,omitempty"`
			StatusURL      string            `json:"status_url,omitempty" yaml:"status_url,omitempty"`
			RunID          string            `json:"run_id" yaml:"run_id"`
			Status         string            `json:"status" yaml:"status"`
			Output         string            `json:"output" yaml:"output"`
			StepOutputs    map[string]string `json:"step_outputs" yaml:"step_outputs"`
			DurationMs     int64             `json:"duration_ms" yaml:"duration_ms"`
			CostUSD        *float64          `json:"cost_usd" yaml:"cost_usd"` // nil below ADMIN (#3590)
			FailedAtStep   string            `json:"failed_at_step" yaml:"failed_at_step"`
			ErrorMessage   string            `json:"error_message" yaml:"error_message"`
			WaitpointToken string            `json:"waitpoint_token" yaml:"waitpoint_token"`
			CurrentStep    string            `json:"current_step" yaml:"current_step"`
			// Deferred-dispatch receipt (delay/debounce path).
			PendingID     string `json:"pending_id" yaml:"pending_id"`
			FireAt        string `json:"fire_at" yaml:"fire_at"`
			Coalesced     bool   `json:"coalesced" yaml:"coalesced"`
			PinnedVersion *int   `json:"pinned_version,omitempty" yaml:"pinned_version,omitempty"`
			Priority      *int   `json:"priority,omitempty" yaml:"priority,omitempty"`
			// Queued: an immediate start accepted into the deferred queue
			// because its concurrency slot was full (Reason
			// "concurrency_limit").
			Queued bool   `json:"queued,omitempty" yaml:"queued,omitempty"`
			Reason string `json:"reason,omitempty" yaml:"reason,omitempty"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&result); err != nil || result.Status == "" {
			return unconfirmed(err)
		}
		// Restricted jobs already have a run ID while scheduled. A deferred
		// routine instead has a pending ID until the dispatcher starts it.
		if result.Status == "SCHEDULED" && !result.Restricted {
			if result.PendingID == "" || !result.Queued && result.FireAt == "" {
				return unconfirmed(nil)
			}
		} else if result.RunID == "" && !(result.Status == "UNKNOWN" && result.PendingID != "") {
			return unconfirmed(nil)
		}
		waitForRun, _ := cmd.Flags().GetBool("wait")
		waitTimeout, _ := cmd.Flags().GetDuration("wait-timeout")
		f := resolvedFormatter(cmd)
		if result.Restricted {
			if waitForRun {
				return waitForRestrictedRoutineRun(cmd, client, result.RunID, waitTimeout)
			}
			return f.AutoHuman(result, func() {
				fmt.Printf("Run %s: %s\n", result.RunID, result.Status)
			})
		}
		if !f.RoutesToHuman() {
			if waitForRun && (result.Status == "IN_PROGRESS" || result.Status == "DEDUPED" || result.Status == "WAITING") {
				return waitForPipelineRun(cmd, client, result.RunID, waitTimeout)
			}
			if err := f.Machine(result); err != nil {
				return err
			}
			if result.Status == "CANCELLED" || result.Status == "CANCELED" {
				return errors.New("routine run cancelled")
			}
			if result.Status == "FAILED" {
				return fmt.Errorf("routine run failed")
			}
			if waitForRun && result.Status == "SCHEDULED" {
				cli.PrintWarning("--wait ignored: a deferred run has no run id until it fires")
			}
			return nil
		}
		if result.Status == "UNKNOWN" && result.PendingID != "" {
			fmt.Printf("Pending %s: UNKNOWN. Check the run history and crewship routine pending get %s before starting again.\n", result.PendingID, result.PendingID)
			return nil
		}
		if result.Status == "SCHEDULED" {
			verb := "Scheduled"
			if result.Coalesced {
				verb = "Debounced (coalesced into existing pending run)"
			}
			if result.Queued {
				fmt.Printf("Queued: another run holds this routine's concurrency slot; pending %s starts when a slot frees\n", result.PendingID)
				fmt.Printf("  status: crewship routine pending get %s\n", result.PendingID)
			} else {
				fmt.Printf("%s: pending %s fires at %s\n", verb, result.PendingID, result.FireAt)
			}
			fmt.Printf("  cancel: crewship routine pending cancel %s\n", result.PendingID)
			if waitForRun {
				// A deferred trigger has no run id yet — nothing to poll.
				cli.PrintWarning("--wait ignored: a deferred run has no run id until it fires. Watch with: crewship routine watch " + args[0])
			}
			return nil
		}
		if result.Status == "IN_PROGRESS" {
			// The async receipt: the run is durable and executing in the
			// background; nothing about its outcome is known yet.
			fmt.Printf("Run %s: IN_PROGRESS (started in the background)\n", result.RunID)
			if waitForRun {
				return waitForPipelineRun(cmd, client, result.RunID, waitTimeout)
			}
			fmt.Printf("  follow: crewship wait --routine %s\n", result.RunID)
			fmt.Printf("  result: crewship routine result %s\n", result.RunID)
			return nil
		}
		if result.Status == "DEDUPED" {
			fmt.Printf("Run %s: DEDUPED (duplicate Idempotency-Key within the dedupe window — this is the original run's id, nothing executed)\n", result.RunID)
			if waitForRun {
				// The original run may still be in flight — poll it to a
				// terminal state so retry loops get the real outcome.
				return waitForPipelineRun(cmd, client, result.RunID, waitTimeout)
			}
			return nil
		}
		fmt.Printf("Run %s: %s (%dms, %s)\n", result.RunID, result.Status, result.DurationMs, usdOrDash("$%.4f", result.CostUSD))
		if result.Status == "CANCELLED" || result.Status == "CANCELED" {
			return routineCancelled(result.ErrorMessage)
		}
		if result.Status == "FAILED" {
			fmt.Printf("  failed at step: %s\n  error: %s\n", result.FailedAtStep, result.ErrorMessage)
			return fmt.Errorf("routine run failed")
		}
		if result.Status == "WAITING" {
			// Waiting on a human approval — NOT a failure. A top-level
			// approval parked the run and released its slot; a held action
			// inside foreach keeps the run running on the server with its
			// slot (#5348). Either way, approve (or reject) to continue it.
			fmt.Printf("  paused at approval step: %s\n", result.CurrentStep)
			fmt.Printf("  approve: crewship routine waitpoints approve %s --comment \"LGTM\"\n", result.WaitpointToken)
			fmt.Printf("  reject:  crewship routine waitpoints reject %s\n", result.WaitpointToken)
			if waitForRun {
				// Block until the waitpoint is resolved and the run
				// finishes — the agent-facing "trigger and get the real
				// outcome" path (previously required hand-rolled polling).
				return waitForPipelineRun(cmd, client, result.RunID, waitTimeout)
			}
			return nil
		}
		if result.Output != "" {
			fmt.Println("\nFinal output:")
			fmt.Println(indent(prettyOutput(result.Output), "  "))
		}
		if len(result.StepOutputs) > 0 {
			fmt.Println("\nStep outputs:")
			for id, out := range result.StepOutputs {
				// Pretty-print structured output in full; only truncate
				// long free-text (prettyOutput returns non-JSON unchanged,
				// so equality means "not JSON").
				rendered := prettyOutput(out)
				if rendered == out && len(rendered) > 200 {
					rendered = rendered[:200] + "..."
				}
				fmt.Printf("  [%s]\n%s\n", id, indent(rendered, "    "))
			}
		}
		return nil
	},
}

// printWaitpointHints prints the "paused at approval step" block the sync
// run path prints, for a run seen parking while --wait polled it. The
// token comes from the workspace waitpoint list filtered to this run;
// best-effort — a lookup failure still names the step and the list
// command, never hides the pause.
func printWaitpointHints(client *cli.Client, runID, stepID string) {
	fmt.Printf("  paused at approval step: %s\n", stepID)
	token := ""
	resp, err := client.Get(fmt.Sprintf("/api/v1/workspaces/%s/pipelines/waitpoints", client.GetWorkspaceID()))
	if err == nil {
		defer resp.Body.Close()
		var rows []waitpointRow
		if cli.CheckError(resp) == nil && json.NewDecoder(resp.Body).Decode(&rows) == nil {
			for _, r := range rows {
				if r.PipelineRunID == runID {
					token = r.Token
					break
				}
			}
		}
	}
	if token == "" {
		fmt.Println("  find the token: crewship routine waitpoints list")
		return
	}
	fmt.Printf("  approve: crewship routine waitpoints approve %s --comment \"LGTM\"\n", token)
	fmt.Printf("  reject:  crewship routine waitpoints reject %s\n", token)
}

// waitForPipelineRun blocks until the routine run reaches a terminal
// status, printing status transitions to stderr and the final outcome to
// stdout. Backs `routine run --wait` for the two receipts that used to
// force callers into hand-rolled poll loops: WAITING (parked on a human
// approval) and DEDUPED (the original run may still be in flight).
func waitForPipelineRun(cmd *cobra.Command, client *cli.Client, runID string, timeout time.Duration) error {
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	start := time.Now()
	var lastStatus string
	detail, err := client.PollPipelineRun(ctx, runID, 2*time.Second, func(d *cli.PipelineRunDetail) {
		if d.Status != lastStatus {
			lastStatus = d.Status
			fmt.Fprintf(os.Stderr, "%s[wait]%s %s status=%s elapsed=%s\n",
				cli.Dim, cli.Reset, runID, d.Status, time.Since(start).Truncate(time.Second))
			if strings.EqualFold(d.Status, "waiting") && resolvedFormatter(cmd).RoutesToHuman() {
				// The run parked on an approval while we were polling (an
				// --async start, or a DEDUPED original). The sync path
				// prints the token and the approve/reject commands from
				// the run response; a polled detail has no token, so look
				// it up — the operator watching this terminal is the one
				// who has to act.
				printWaitpointHints(client, runID, d.CurrentStep)
			}
		}
	})
	if err != nil {
		// DeadlineExceeded only — a Ctrl-C (context.Canceled) must not
		// masquerade as "timed out".
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("timed out after %s waiting for run %s — keep waiting with: crewship wait --routine %s",
				time.Since(start).Truncate(time.Second), runID, runID)
		}
		return err
	}

	if f := resolvedFormatter(cmd); !f.RoutesToHuman() {
		if err := f.Machine(detail); err != nil {
			return err
		}
		switch strings.ToLower(detail.Status) {
		case "failed", "interrupted", "cancelled", "canceled", "needs_reconciliation":
			return fmt.Errorf("routine run %s", detail.Status)
		}
		return nil
	}

	fmt.Printf("Run %s: %s (%dms, %s)\n",
		detail.ID, strings.ToUpper(detail.Status), detail.DurationMs, usdOrDash("$%.4f", detail.CostUSD))
	switch strings.ToLower(detail.Status) {
	case "failed", "interrupted":
		// Parity with agent runs (cmd_run.go): ping the operator who
		// walked away from an unattended --wait, so a routine failure
		// isn't silent. Respects the same opt-in + long-run threshold.
		maybeNotifyRunComplete(start, detail.PipelineSlug, "FAILED")
		fmt.Printf("  failed at step: %s\n  error: %s\n", detail.FailedAtStep, detail.ErrorMessage)
		return fmt.Errorf("routine run failed")
	case "cancelled", "canceled":
		return routineCancelled(detail.ErrorMessage)
	case "needs_reconciliation":
		return fmt.Errorf("routine run needs_reconciliation; inspect the run before retrying")
	}
	// Success terminal — notify like agent runs do on "done".
	maybeNotifyRunComplete(start, detail.PipelineSlug, "COMPLETED")
	if detail.Output != "" {
		fmt.Println("\nFinal output:")
		fmt.Println(indent(detail.Output, "  "))
	}
	return nil
}

var pipelineDryRunCmd = &cobra.Command{
	Use:   "dry-run <slug>",
	Short: "Preview what a routine would do without invoking agents",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		inputsRaw, _ := cmd.Flags().GetString("inputs")

		var body bytes.Buffer
		if inputsRaw != "" {
			var inputs map[string]any
			if err := json.Unmarshal([]byte(inputsRaw), &inputs); err != nil {
				return fmt.Errorf("parse --inputs JSON: %w", err)
			}
			_ = json.NewEncoder(&body).Encode(map[string]any{"inputs": inputs})
		} else {
			body.WriteString(`{"inputs":{}}`)
		}

		client := newAPIClient()
		ws := client.GetWorkspaceID()
		resp, err := client.Post(fmt.Sprintf("/api/v1/workspaces/%s/pipelines/%s/dry_run", ws, args[0]), &body)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		var result dryRunResult
		if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
			return fmt.Errorf("decode dry_run response: %w", err)
		}
		if result.WouldExecute == nil {
			result.WouldExecute = []dryRunStep{}
		}
		// A dry run's whole purpose is to be inspected before committing to a
		// real one, which makes it one of the commands most likely to sit in
		// front of a decision in a script. The machine form also keeps the
		// FULL rendered prompt — the human preview cuts it at 300 characters,
		// and "would this prompt do the right thing" is not a question you can
		// answer from the first 300 characters.
		return resolvedFormatter(cmd).AutoHuman(result, func() {
			fmt.Printf("Dry run: %s (estimated %dms, %s total)\n\n", result.Status, result.DurationMs, usdOrDash("$%.4f", result.CostUSD))
			for i, s := range result.WouldExecute {
				fmt.Printf("Step %d [%s] (%s):\n", i+1, s.StepID, s.StepType)
				if s.WouldCallAgent != "" {
					fmt.Printf("  would call agent: %s\n", s.WouldCallAgent)
				}
				if s.WouldCallSlug != "" {
					fmt.Printf("  would call routine: %s\n", s.WouldCallSlug)
				}
				if s.TierAdapter != "" {
					fmt.Printf("  resolved tier: %s/%s\n", s.TierAdapter, s.TierModel)
				}
				if s.EstimatedCost > 0 {
					fmt.Printf("  estimated cost: $%.4f\n", s.EstimatedCost)
				}
				if s.WouldPass != "" {
					preview := s.WouldPass
					if len(preview) > 300 {
						preview = preview[:300] + "..."
					}
					fmt.Printf("  rendered prompt:\n%s\n", indent(preview, "    "))
				}
				fmt.Println()
			}
		})
	},
}

// dryRunStep is one step a dry run would execute.
//
// The JSON tags MUST match the server-side wire names — the server marshals
// types.RunResult.WouldExecute with `json:"would_execute,omitempty"`
// (internal/pipeline/types.go). This struct once used `json:"WouldExecute"`,
// which never matched the wire, so the CLI silently rendered "0 steps" for
// every dry run regardless of what the server returned.
type dryRunStep struct {
	StepID         string  `json:"step_id" yaml:"step_id"`
	StepType       string  `json:"step_type" yaml:"step_type"`
	WouldCallAgent string  `json:"would_call_agent,omitempty" yaml:"would_call_agent,omitempty"`
	WouldCallSlug  string  `json:"would_call_pipeline,omitempty" yaml:"would_call_pipeline,omitempty"`
	WouldPass      string  `json:"would_pass,omitempty" yaml:"would_pass,omitempty"`
	TierAdapter    string  `json:"tier_adapter,omitempty" yaml:"tier_adapter,omitempty"`
	TierModel      string  `json:"tier_model,omitempty" yaml:"tier_model,omitempty"`
	EstimatedCost  float64 `json:"estimated_cost_usd,omitempty" yaml:"estimated_cost_usd,omitempty"`
}

// dryRunResult is the machine-readable form of `routine dry-run`.
type dryRunResult struct {
	Status       string       `json:"status" yaml:"status"`
	DurationMs   int64        `json:"duration_ms" yaml:"duration_ms"`
	CostUSD      *float64     `json:"cost_usd" yaml:"cost_usd"` // nil below ADMIN (#3590)
	WouldExecute []dryRunStep `json:"would_execute" yaml:"would_execute"`
}

var pipelineDeleteCmd = &cobra.Command{
	Use:   "delete <slug>",
	Short: "Soft-delete a routine (hidden but row preserved for audit)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		if err := confirmAction(cmd, fmt.Sprintf("Delete routine %q?", args[0])); err != nil {
			return err
		}
		client := newAPIClient()
		ws := client.GetWorkspaceID()
		resp, err := client.Do("DELETE", fmt.Sprintf("/api/v1/workspaces/%s/pipelines/%s", ws, args[0]), nil)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		fmt.Printf("Deleted routine %s\n", args[0])
		return nil
	},
}

var pipelineRunsCmd = &cobra.Command{
	Use:   "runs <slug>",
	Short: "List recent invocations for a routine (from journal)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		limit, _ := cmd.Flags().GetInt("limit")
		if limit <= 0 {
			limit = 20
		}
		client := newAPIClient()
		ws := client.GetWorkspaceID()
		path := fmt.Sprintf("/api/v1/workspaces/%s/pipelines/%s/runs?limit=%d", ws, args[0], limit)
		resp, err := client.Get(path)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		// Explicit yaml tags matching each json tag — gopkg.in/yaml.v3
		// does NOT fall back to a json tag when no yaml tag is present,
		// it lowercases the raw Go field name instead (EntryType ->
		// "entrytype" rather than "entry_type"). Without the yaml tag,
		// --format yaml and --format json would return the same data
		// under different key casing (#1211) — this struct only gained
		// --format yaml support in this same change (#1195), so this
		// keeps the two in sync from the start.
		var rows []struct {
			ID        string `json:"id" yaml:"id"`
			Timestamp string `json:"ts" yaml:"ts"`
			EntryType string `json:"entry_type" yaml:"entry_type"`
			Severity  string `json:"severity" yaml:"severity"`
			Summary   string `json:"summary" yaml:"summary"`
			RunID     string `json:"run_id" yaml:"run_id"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&rows); err != nil {
			return fmt.Errorf("decode response: %w", err)
		}
		// AutoHuman keeps the hand-crafted tabwriter view byte-identical
		// for table/quiet/default while routing --format json/yaml/ndjson
		// to the full (untruncated) rows — the RUN_ID column is clipped
		// to 16 chars for the human table, but scripts need the full id
		// to feed diff/inspect/explain (#1193).
		return newFormatter().AutoHuman(rows, func() {
			if len(rows) == 0 {
				fmt.Println("No runs yet for this routine.")
				return
			}
			w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(w, "TS\tTYPE\tSEVERITY\tRUN_ID\tSUMMARY")
			for _, r := range rows {
				runID := r.RunID
				if len(runID) > 16 {
					runID = runID[:16] + "…"
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", r.Timestamp, r.EntryType, r.Severity, runID, r.Summary)
			}
			w.Flush()
		})
	},
}

// slugifyName mirrors internal/sidecar.slugifyForPipelines so a name
// passed via --name on the CLI produces the same slug the sidecar
// would mint for the same name from an in-container agent. Keeps
// the two save flows interchangeable.
// readBatchItems parses a --batch file into run_batch items. Accepts a
// JSON array of input objects OR JSONL (one input object per line). The
// run-level --tag/--metadata flags apply to every item.
func readBatchItems(path string, tags []string, metadataRaw string) ([]map[string]any, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read batch file: %w", err)
	}
	var metadata map[string]any
	if metadataRaw != "" {
		if err := json.Unmarshal([]byte(metadataRaw), &metadata); err != nil {
			return nil, fmt.Errorf("parse --metadata JSON: %w", err)
		}
	}
	build := func(inputs map[string]any) map[string]any {
		item := map[string]any{"inputs": inputs}
		if len(tags) > 0 {
			item["tags"] = tags
		}
		if metadata != nil {
			item["metadata"] = metadata
		}
		return item
	}
	trimmed := strings.TrimSpace(string(data))
	var items []map[string]any
	if strings.HasPrefix(trimmed, "[") {
		var arr []map[string]any
		if err := json.Unmarshal(data, &arr); err != nil {
			return nil, fmt.Errorf("parse batch JSON array: %w", err)
		}
		for _, inputs := range arr {
			items = append(items, build(inputs))
		}
	} else {
		for _, line := range strings.Split(trimmed, "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			var inputs map[string]any
			if err := json.Unmarshal([]byte(line), &inputs); err != nil {
				return nil, fmt.Errorf("parse batch line %q: %w", line, err)
			}
			items = append(items, build(inputs))
		}
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("batch file %s has no input sets", path)
	}
	return items, nil
}

func slugifyName(name string) string {
	var out []rune
	prevHyphen := true
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			out = append(out, r)
			prevHyphen = false
		case r == '-' || r == '_':
			out = append(out, r)
			prevHyphen = true
		case r == ' ' || r == '.' || r == '/' || r == ':':
			if !prevHyphen {
				out = append(out, '-')
				prevHyphen = true
			}
		}
	}
	for len(out) > 0 && (out[len(out)-1] == '-' || out[len(out)-1] == '_') {
		out = out[:len(out)-1]
	}
	if len(out) > 64 {
		out = out[:64]
	}
	return string(out)
}

// indent prefixes every line in s with the given indent. Cheaper
// than pulling in a markdown library for what's basically text
// alignment in error/output blocks.
func indent(s, prefix string) string {
	if s == "" {
		return s
	}
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		lines[i] = prefix + line
	}
	return strings.Join(lines, "\n")
}

func init() {
	pipelineListCmd.Flags().String("order", "popularity", "sort order: popularity | recent | name")
	pipelineListCmd.Flags().String("search", "", "words that must all appear in a routine's name, slug, description or step text")
	pipelineListCmd.Flags().String("tag", "", "filter routines by definition tag (cross-crew discovery)")
	pipelineListCmd.Flags().String("status", "", "filter by governance status: active | proposed | disabled")
	// No local --format flag here. It used to shadow the global one, taking
	// the `-f` shorthand with it, so `routine get -f json` worked while
	// `-f yaml` and `-f ndjson` were rejected by a command that advertised
	// all five in its help (#2086). The global persistent flag now reaches
	// this command like every other.
	pipelineRunsCmd.Flags().Int("limit", 20, "max number of run entries to return (1-500)")

	pipelineSaveCmd.Flags().String("name", "", "human-readable name (REQUIRED; slug derived from this)")
	pipelineSaveCmd.Flags().String("description", "", "one-line description shown in [AVAILABLE ROUTINES] block")
	pipelineSaveCmd.Flags().String("definition", "", "path to a JSON DSL file (REQUIRED)")
	pipelineSaveCmd.Flags().String("author-crew", "", "crew slug or id that owns this routine (REQUIRED)")
	pipelineSaveCmd.Flags().String("author-agent", "", "agent slug or id the routine ACTS AS (must be in --author-crew). Required for a crewship issue.comment step")
	pipelineSaveCmd.Flags().String("sample-inputs", "", "JSON inputs the test_run uses to validate the DSL")
	pipelineSaveCmd.Flags().String("change-summary", "", "one-line note stored on the version row (shown by 'routine versions' and the versions UI)")
	// B8 (#2359): the trigger is created in the SAME transaction as the
	// routine — either everything commits, or nothing does.
	pipelineSaveCmd.Flags().String("cron", "", "cron expression for a schedule trigger, created atomically with the routine (e.g. \"0 9 * * 1-5\")")
	pipelineSaveCmd.Flags().String("timezone", "", "IANA timezone the --cron expression is evaluated in (default UTC)")
	pipelineSaveCmd.Flags().String("catchup-policy", "", "skip|once|all — what happens to occurrences missed while the schedule was off (default once)")
	pipelineSaveCmd.Flags().Int("max-consecutive-failures", 0, "circuit-breaker trip threshold for the schedule (default 5)")
	pipelineSaveCmd.Flags().Bool("trigger-manual", false, "explicitly declare the routine has no trigger, instead of just omitting one")
	pipelineSaveCmd.Flags().Bool("draft", false, "create the trigger disabled and raise one approval item instead of activating it immediately")
	// StringArray, not StringSlice: a slice flag comma-splits its value,
	// which would tear apart a JSON list or a comma-bearing string preset.
	pipelineSaveCmd.Flags().StringArray("trigger-inputs", nil, "preset input for the --cron schedule as key=value (repeatable); the same save is how a 409 schedule_conflict on re-save is escaped")

	pipelineRunCmd.Flags().String("inputs", "", "JSON inputs for the run (e.g. '{\"since\":\"yesterday\"}')")
	pipelineRunCmd.Flags().String("invoking-crew", "", "crew_id to record as the invoker (cross-crew reuse audit)")
	pipelineRunCmd.Flags().String("tier-override", "", "force every agent_run step onto a tier (trivial|fast|moderate|smart). Step-level model_override still wins. Empty = use authored complexity.")
	pipelineRunCmd.Flags().StringSlice("tag", nil, "attach tag(s) to the run for filtering/grouping (repeatable; max 10)")
	pipelineRunCmd.Flags().String("metadata", "", "JSON object stored on the run + exposed to steps (e.g. '{\"source\":\"manual\"}')")
	pipelineRunCmd.Flags().String("batch", "", "path to a JSONL/JSON-array file of input sets — fan out N runs (tagged batch:<id>)")
	pipelineRunCmd.Flags().Int("delay", 0, "defer the run N seconds (parked in pending_runs; returns SCHEDULED)")
	pipelineRunCmd.Flags().Int("ttl", 0, "expire a deferred run if not dispatched within N seconds (a run queued for a full concurrency slot defaults to 3600)")
	pipelineRunCmd.Flags().Bool("reject-if-busy", false, "when the routine's concurrency slot is full, fail with 429 instead of queuing the start (the default queues it and returns SCHEDULED)")
	pipelineRunCmd.Flags().String("debounce-key", "", "coalesce burst triggers sharing this key into one run")
	pipelineRunCmd.Flags().Int("debounce-window", 0, "debounce window in seconds (default 30) — fires this long after the last trigger")
	pipelineRunCmd.Flags().Int("debounce-max", 0, "max debounce extension in seconds (a continuously-retriggered key still fires by then)")
	pipelineRunCmd.Flags().Int("priority", 0, "dispatch priority for deferred runs (higher fires first)")
	pipelineRunCmd.Flags().String("fire-at", "", "one-time start: park the run until this RFC3339 instant (with offset), pinned to the recipe version that passed preflight; returns SCHEDULED. Cannot be combined with --delay/--ttl/--debounce-key")
	pipelineRunCmd.Flags().Int("pinned-version", 0, "run this archived recipe version instead of HEAD (immediate or --fire-at starts only; 404 if the version does not exist)")
	pipelineRunCmd.Flags().Int("version", 0, "run an archived recipe version; alias of --pinned-version")
	pipelineRunCmd.Flags().String("expected-hash", "", "require this SHA-256 definition hash and pin the verified recipe (immediate starts only; 409 if HEAD changed)")
	pipelineRunCmd.Flags().Bool("async", false, "send Prefer: respond-async — return the 202 {run_id, status: IN_PROGRESS} receipt as soon as the run is durable instead of waiting for it to finish; combine with --wait to poll it to a terminal status")
	pipelineRunCmd.Flags().String("idempotency-key", "", "dedupe key — a duplicate key within the TTL window returns the original run as DEDUPED instead of executing again (sent as the Idempotency-Key header)")
	pipelineRunCmd.Flags().Int("idempotency-ttl", 0, "dedupe window in seconds for --idempotency-key (0 = server default, 24h)")
	pipelineRunCmd.Flags().Bool("wait", false, "block until the run reaches a terminal status — polls through WAITING approvals and DEDUPED originals instead of returning the receipt")
	pipelineRunCmd.Flags().Duration("wait-timeout", 30*time.Minute, "maximum time --wait polls before giving up (0 = forever)")

	pipelineDryRunCmd.Flags().String("inputs", "", "JSON inputs for the dry-run preview")

	pipelineDeleteCmd.Flags().BoolP("yes", "y", false, "Skip confirmation")

	pipelineCmd.AddCommand(pipelineListCmd)
	pipelineCmd.AddCommand(pipelineGetCmd)
	pipelineCmd.AddCommand(pipelineSaveCmd)
	pipelineCmd.AddCommand(pipelineRunCmd)
	pipelineCmd.AddCommand(pipelineDryRunCmd)
	pipelineCmd.AddCommand(pipelineDeleteCmd)
	pipelineCmd.AddCommand(pipelineRunsCmd)
}
