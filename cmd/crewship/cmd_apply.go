package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/manifest"
)

// applyCmd is the kubectl-style entry point for declarative workspace
// management. A manifest is a YAML (or JSON) file that describes a
// crew or a whole workspace as data: agents, skills, credentials,
// MCP servers, devcontainer. Apply converges the target workspace
// toward that state through normal REST calls — no direct DB writes,
// so RBAC and audit logging behave identically to UI clicks.
//
// Examples:
//
//	crewship apply --file crew.yaml
//	crewship apply --file team.workspace.yaml --strict
//	crewship apply --file crew.yaml --from-env
//	crewship apply --file crew.yaml --secrets-file secrets.env
//	crewship apply --file crew.yaml --dry-run
//	crewship apply --file crew.yaml --replace --yes
var applyCmd = &cobra.Command{
	Use:   "apply",
	Short: "Apply a workspace manifest (crew, agents, skills, credentials)",
	Long: `Apply a YAML manifest that describes a crew or workspace. Re-running
apply is idempotent: missing resources are created, existing ones are
updated to match the manifest, AND resources that disappeared from the
manifest are deleted (manifest = source of truth, like Terraform). Any
destructive operation prompts for confirmation unless --yes is set.

Conflict modes (mutually exclusive):
  default        Sync: create / update / delete to match manifest
  --strict       Fail if any resource in the manifest already exists
  --replace      Delete every matching resource before recreating it

Pass --no-delete to refuse any run whose plan would destroy something.
It outranks --yes, and it fails the dry run too, so "this apply deletes
nothing" is a claim CI can check rather than one a human has to read a
plan carefully enough to make. Worth defaulting to on production: an
agent's Composio OAuth binding is a browser consent, so deleting one is
not a rollback away.

Credential values are NEVER stored in the manifest itself. By default
declared credentials are created as PENDING slots that show up in the
UI as "Needs value". Pass --from-env to read values from environment
variables named after the credential's env: field, or --secrets-file
to load them from a KEY=VALUE file.`,
	RunE: runApply,
}

func init() {
	// `-f` is the global shorthand for --format; manifest's "file"
	// flag therefore goes long-form only. The string still mirrors
	// kubectl's `kubectl apply -f` enough that users find it by
	// reading the help.
	applyCmd.Flags().String("file", "", "Path to manifest YAML/JSON file (use - for stdin)")
	applyCmd.Flags().Bool("dry-run", false, "Validate and show the plan without making changes")
	applyCmd.Flags().Bool("strict", false, "Fail if any resource already exists")
	applyCmd.Flags().Bool("replace", false, "Delete and recreate existing resources (destructive)")
	applyCmd.Flags().Bool("from-env", false, "Read credential values from process environment")
	applyCmd.Flags().String("secrets-file", "", "Load credential values from a KEY=VALUE file")
	applyCmd.Flags().Bool("skip-test-gate", false, "Forward skip_test_gate=true on routine save (requires OWNER/ADMIN role server-side)")
	applyCmd.Flags().Bool("skip-governance-gate", false, "Forward skip_governance_gate=true so risky routines land active instead of queued for approval (requires OWNER/ADMIN)")
	applyCmd.Flags().Bool("no-delete", false, "Refuse the run if the plan would delete anything (outranks --yes)")
	applyCmd.Flags().BoolP("yes", "y", false, "Skip confirmation prompts (required for destructive plans in non-TTY)")
	_ = applyCmd.MarkFlagRequired("file")

	rootCmd.AddCommand(applyCmd)
}

func runApply(cmd *cobra.Command, args []string) error {
	if err := requireAuth(); err != nil {
		return err
	}
	if err := requireWorkspace(); err != nil {
		return err
	}

	path, _ := cmd.Flags().GetString("file")
	if path == "" {
		return fmt.Errorf("--file is required (path to manifest YAML or '-' for stdin)")
	}
	dryRun, _ := cmd.Flags().GetBool("dry-run")
	strict, _ := cmd.Flags().GetBool("strict")
	replace, _ := cmd.Flags().GetBool("replace")
	fromEnv, _ := cmd.Flags().GetBool("from-env")
	secretsFile, _ := cmd.Flags().GetString("secrets-file")
	skipTestGate, _ := cmd.Flags().GetBool("skip-test-gate")
	skipGovGate, _ := cmd.Flags().GetBool("skip-governance-gate")
	noDelete, _ := cmd.Flags().GetBool("no-delete")
	yes, _ := cmd.Flags().GetBool("yes")

	if strict && replace {
		return fmt.Errorf("--strict and --replace are mutually exclusive")
	}

	bundle, err := loadManifestBundle(path)
	if err != nil {
		return err
	}
	if err := bundle.Validate(); err != nil {
		return err
	}

	mode := manifest.ApplyUpsert
	switch {
	case strict:
		mode = manifest.ApplyStrict
	case replace:
		mode = manifest.ApplyReplace
	}

	secrets, err := buildSecretsSource(fromEnv, secretsFile)
	if err != nil {
		return err
	}

	client := manifest.NewClientFromCLI(newAPIClient())

	// Two-pass run: build plan, render it, prompt on destructive
	// operations, then execute. The plan-then-confirm shape mirrors
	// `terraform plan && terraform apply` so users always know what
	// they're about to mutate.
	plan, err := manifest.BuildPlan(cmd.Context(), client, bundle, manifest.Options{
		Mode:               mode,
		Secrets:            secrets,
		SkipTestGate:       skipTestGate,
		SkipGovernanceGate: skipGovGate,
		BaseDir:            manifestBaseDir(path),
	})
	if err != nil {
		return err
	}

	printPlan(plan, dryRun)

	// Before the dry-run exit, so the rehearsal and the performance
	// agree: a plan --no-delete would refuse has to fail the dry run
	// too, or the check people run in CI passes on a run that won't.
	if noDelete {
		if err := refuseDeletes(plan); err != nil {
			printWarnings(plan)
			return err
		}
	}

	if plan.Refusal != nil && !dryRun {
		printWarnings(plan)
		return fmt.Errorf("nothing was applied: %w", plan.Refusal)
	}

	if dryRun {
		printSummary(plan, nil, nil)
		// A dry run is exactly where "what will NOT happen" belongs: it is
		// the preview someone reads before committing, and the first version
		// of this printed skips only on the real run — so the plan quietly
		// omitted the one channel it was not going to create.
		printSkipped(plan)
		printWarnings(plan)
		// Still a success: a CI job that only looks for drift may run under
		// a role that could not apply the plan.
		if plan.Refusal != nil {
			fmt.Fprintf(os.Stdout, "\n%sApply would be refused:%s %v\n", cli.Yellow, cli.Reset, plan.Refusal)
		}
		return nil
	}

	if plan.HasDestructive() && !yes {
		_, _, _, deletes := plan.Summary()
		question := fmt.Sprintf("Plan includes %d destructive operation%s. Continue?", deletes, plural(deletes))
		if !confirmInteractive(question) {
			return fmt.Errorf("aborted")
		}
		yes = true
	}

	result, err := manifest.Apply(cmd.Context(), client, bundle, manifest.Options{
		Mode:    mode,
		Secrets: secrets,
		Yes:     yes,
		// Passed through as well as checked above. refuseDeletes judged
		// the plan we rendered; Apply builds its own from a fresh read,
		// and a delete that appeared in between would otherwise execute
		// under --yes — which is how CI invokes this.
		NoDelete:           noDelete,
		SkipTestGate:       skipTestGate,
		SkipGovernanceGate: skipGovGate,
		BaseDir:            manifestBaseDir(path),
		OnReport:           func(string) { /* plan already printed */ },
	})
	// Any error from Apply means nothing was committed past the
	// point of failure — print whatever summary we have and bail.
	// ErrConfirmationRequired specifically maps to a user-facing
	// "aborted" so the operator sees what to do (pass --yes or
	// remove the destructive operation from the manifest) rather
	// than a confusing wrapped-error message. Treating it as a
	// successful exit (the previous behaviour) would let the
	// remainder of this function deref a possibly-nil result and
	// fool downstream tooling into thinking apply succeeded.
	if err != nil {
		printSummary(plan, result, err)
		printNotApplied(result)
		printSkipped(plan)
		printWarnings(plan)
		if errors.Is(err, manifest.ErrConfirmationRequired) {
			return fmt.Errorf("aborted: destructive plan requires confirmation (pass --yes)")
		}
		return err
	}

	printSummary(plan, result, nil)

	if result != nil && len(result.PendingCredentials) > 0 {
		fmt.Fprintln(os.Stdout)
		fmt.Fprintf(os.Stdout, "%sPENDING credentials (set values in the UI, or via 'crewship credential update'):%s\n",
			cli.Yellow, cli.Reset)
		seen := map[string]bool{}
		for _, env := range result.PendingCredentials {
			if seen[env] {
				continue
			}
			seen[env] = true
			fmt.Fprintf(os.Stdout, "  - %s\n", env)
		}
	}
	printSkipped(plan)
	printWarnings(plan)

	provisionHintForCrews(bundle)
	return nil
}

// printWarnings emits the yellow "Warnings:" block at the tail of an
// apply run. Called from every exit path that has built a Plan —
// dry-run, apply-error, success — so the operator never silently
// loses pre-flight advisories. No-op when there are none.
func printWarnings(plan *manifest.Plan) {
	if plan == nil || len(plan.Warnings) == 0 {
		return
	}
	fmt.Fprintln(os.Stdout)
	fmt.Fprintf(os.Stdout, "%sWarnings:%s\n", cli.Yellow, cli.Reset)
	for _, w := range plan.Warnings {
		fmt.Fprintf(os.Stdout, "  ! %s\n", w)
	}
}

// loadManifestBundle reads from a file path, or from stdin when the
// path is "-". The "-" sentinel matches POSIX convention used by
// every tool that reads optional file input (curl, jq, kubectl).
//
// Stdin is hard-capped at the same 4 MiB ceiling LoadFile enforces.
// io.LimitReader silently truncates on overflow, so reading +1 byte
// past the limit + comparing length is the only way to distinguish
// "exactly 4 MiB" from "more than 4 MiB"; without that distinction,
// a 10 MiB pipe would parse-and-apply the first 4 MiB and skip the
// rest, producing partially-applied sync state — unsafe given
// destructive defaults.
func loadManifestBundle(path string) (*manifest.Bundle, error) {
	if path != "-" {
		return manifest.LoadFile(path)
	}
	const maxStdinManifestBytes = 4 << 20
	data, err := io.ReadAll(io.LimitReader(os.Stdin, maxStdinManifestBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read stdin: %w", err)
	}
	if len(data) > maxStdinManifestBytes {
		return nil, fmt.Errorf("manifest from stdin exceeds %d bytes; split the file or write it to disk first", maxStdinManifestBytes)
	}
	return manifest.Load(data)
}

func printPlan(plan *manifest.Plan, dryRun bool) {
	if plan == nil {
		return
	}
	if len(plan.Items) == 0 {
		fmt.Println("(no resources)")
		return
	}
	header := "Plan:"
	if dryRun {
		header = "Plan (dry-run, nothing will change):"
	}
	fmt.Fprintln(os.Stdout)
	fmt.Fprintln(os.Stdout, header)
	fmt.Fprint(os.Stdout, plan.Render())
}

// printSummary writes the one line most readers actually read.
//
// applyErr is not decoration: on a failed run the counters describe a
// PREFIX of the plan, because Apply stops at the first error. Printed
// under the word "Applied:" that prefix reads as the whole job — which
// is how a production run that uploaded none of its ten crew files was
// filed as done, leaving a routine on the stale script it was being
// fixed to replace. "Applied:" is therefore reserved for a run that
// finished; a failed one says FAILED and keeps the counters as
// evidence, not as a verdict.
func printSummary(plan *manifest.Plan, result *manifest.Result, applyErr error) {
	if plan == nil {
		return
	}
	c, u, n, d := plan.Summary()
	notCompared := ""
	if count := plan.NotCompared(); count > 0 {
		notCompared = fmt.Sprintf(" %d not fully compared: your role cannot read all of their values.", count)
	}
	fmt.Fprintln(os.Stdout)
	if result == nil {
		if applyErr != nil {
			// Failed before executing anything (confirmation refused, a
			// guard tripped). A "Plan:" line here would be the last
			// thing printed and would read like a completed dry run.
			fmt.Fprintf(os.Stdout, "%sFAILED: nothing was applied.%s\n", cli.Red, cli.Reset)
			return
		}
		fmt.Fprintf(os.Stdout, "Plan: %d to create, %d to update, %d unchanged, %d to delete.%s\n", c, u, n, d, notCompared)
		return
	}
	if applyErr != nil {
		fmt.Fprintf(os.Stdout,
			"%sFAILED after %d created, %d updated, %d unchanged, %d deleted — the manifest was NOT fully applied.%s\n",
			cli.Red, result.Created, result.Updated, result.Unchanged, result.Deleted, cli.Reset)
		return
	}
	fmt.Fprintf(os.Stdout, "Applied: %d created, %d updated, %d unchanged, %d deleted.%s\n",
		result.Created, result.Updated, result.Unchanged, result.Deleted, notCompared)
}

// printNotApplied names the item the run died on and every item behind
// it that was never attempted.
//
// The counters say how far the run got; this says what it left. Without
// it the operator's next move is to guess, and the guess that costs the
// most is "the summary said created, so it's there" — verified against
// a `files list` that shows the right filename holding the wrong bytes.
func printNotApplied(result *manifest.Result) {
	if result == nil || result.FailedItem == "" {
		return
	}
	fmt.Fprintln(os.Stdout)
	fmt.Fprintf(os.Stdout, "%sNOT APPLIED:%s\n", cli.Red, cli.Reset)
	fmt.Fprintf(os.Stdout, "  x %s  <- failed here\n", result.FailedItem)
	for _, line := range result.NotApplied {
		fmt.Fprintf(os.Stdout, "    %s  (never attempted)\n", line)
	}
	fmt.Fprintf(os.Stdout, "  %sApply stops at the first failure and is idempotent — fix the cause and re-run.%s\n",
		cli.Dim, cli.Reset)
}

// refuseDeletes implements --no-delete: a plan carrying any destructive
// operation is rejected before a single mutation is issued.
//
// Deleting an agent takes its memory and its Composio OAuth binding
// with it, and that binding is a browser consent no manifest can
// replay — an unintended delete is not a rollback away, it is a person
// away. Sync mode makes deletion the DEFAULT for anything that fell out
// of the file, so the guard has to be a flag on the run and not a
// property of the manifest, and it deliberately outranks --yes: --yes
// is the flag every automated invocation already carries, so a guard it
// could switch off would not be one.
func refuseDeletes(plan *manifest.Plan) error {
	deletes := plan.Deletes()
	if len(deletes) == 0 {
		return nil
	}
	fmt.Fprintln(os.Stdout)
	fmt.Fprintf(os.Stdout, "%sREFUSED (--no-delete): the plan would destroy %d resource%s:%s\n",
		cli.Red, len(deletes), plural(len(deletes)), cli.Reset)
	for _, line := range deletes {
		fmt.Fprintf(os.Stdout, "  %s\n", line)
	}
	return fmt.Errorf("--no-delete: plan contains %d destructive operation%s; re-add the resource to the manifest or drop --no-delete",
		len(deletes), plural(len(deletes)))
}

// provisionHintForCrews prints a note for every crew with a
// devcontainer block, suggesting the chained provision command. The
// original `--provision` flag promised to do this automatically; that
// implementation was incomplete (no slug-to-id resolution, no progress
// streaming after the apply CLI had already exited), so we surface a
// hint instead. Operators who want to chain it run:
//
//	crewship apply --file x.yaml && crewship crew provision <slug>
func provisionHintForCrews(b *manifest.Bundle) {
	var slugs []string
	for i := range b.Documents {
		doc := &b.Documents[i]
		if doc.Spec != nil && doc.Spec.Devcontainer != nil {
			slugs = append(slugs, doc.Metadata.Slug)
		}
	}
	for i := range b.Workspaces {
		for j := range b.Workspaces[i].Spec.Crews {
			crew := &b.Workspaces[i].Spec.Crews[j]
			if crew.Devcontainer != nil {
				slugs = append(slugs, crew.EffectiveSlug(b.Workspaces[i].Metadata))
			}
		}
	}
	if len(slugs) == 0 {
		return
	}
	fmt.Fprintln(os.Stdout)
	fmt.Fprintf(os.Stdout, "Next: build crew containers with:\n")
	for _, s := range slugs {
		fmt.Fprintf(os.Stdout, "  crewship crew provision %s\n", s)
	}
}

// printSkipped reports things the manifest declared that this run could not
// apply, each naming what has to be supplied.
//
// Deliberately not folded into warnings: a warning is advisory, this is a
// thing the file asked for and the run did not do. Naming the variable is
// what turns "why is Discord not there?" into a one-line answer.
func printSkipped(plan *manifest.Plan) {
	if plan == nil || len(plan.Skipped) == 0 {
		return
	}
	fmt.Fprintln(os.Stdout)
	fmt.Fprintf(os.Stdout, "%sSKIPPED (declared but not applied):%s\n", cli.Yellow, cli.Reset)
	for _, line := range plan.Skipped {
		fmt.Fprintf(os.Stdout, "  - %s\n", line)
	}
}

func buildSecretsSource(fromEnv bool, secretsFile string) (manifest.CredentialSource, error) {
	var chain manifest.ChainSecretsSource
	if secretsFile != "" {
		m, err := loadSecretsFile(secretsFile)
		if err != nil {
			return nil, err
		}
		chain = append(chain, m)
	}
	if fromEnv {
		chain = append(chain, manifest.EnvSecretsSource{Lookup: os.LookupEnv})
	}
	if len(chain) == 0 {
		return manifest.NoSecretsSource{}, nil
	}
	return chain, nil
}

// loadSecretsFile parses a KEY=VALUE file. Lines starting with # are
// comments; blank lines are skipped; values may be quoted with single
// or double quotes (Compose's `.env` shape). No env-var expansion —
// the file is the source of truth, mirroring how docker-compose
// treats --env-file.
func loadSecretsFile(path string) (manifest.MapSecretsSource, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open secrets file: %w", err)
	}
	defer f.Close()

	out := manifest.MapSecretsSource{}
	scanner := bufio.NewScanner(f)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		idx := strings.IndexByte(line, '=')
		if idx <= 0 {
			return nil, fmt.Errorf("%s:%d: expected KEY=VALUE", path, lineNo)
		}
		key := strings.TrimSpace(line[:idx])
		val := strings.TrimSpace(line[idx+1:])
		if len(val) >= 2 && (val[0] == val[len(val)-1]) && (val[0] == '"' || val[0] == '\'') {
			val = val[1 : len(val)-1]
		}
		out[key] = val
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read secrets file: %w", err)
	}
	return out, nil
}

// confirmInteractive prompts on stdin. Returns true only on explicit
// "y" or "yes" (case-insensitive). Empty input or a closed stdin
// (CI / non-TTY without --yes) returns false so destructive plans
// never run without explicit acknowledgement.
func confirmInteractive(prompt string) bool {
	fmt.Fprintf(os.Stderr, "%s [y/N] ", prompt)
	reader := bufio.NewReader(os.Stdin)
	line, err := reader.ReadString('\n')
	if err != nil {
		return false
	}
	line = strings.ToLower(strings.TrimSpace(line))
	return line == "y" || line == "yes"
}

// manifestBaseDir returns the directory relative CrewFile.Src paths resolve
// against: the manifest file's directory, or "" (= process cwd) for stdin.
func manifestBaseDir(file string) string {
	if file == "" || file == "-" {
		return ""
	}
	return filepath.Dir(file)
}
