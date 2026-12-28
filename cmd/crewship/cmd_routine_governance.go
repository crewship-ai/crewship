package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/crewship-ai/crewship/internal/cli"
)

// Routine governance CLI parity for the maker-checker + airbag endpoints:
//   approve  POST /api/v1/workspaces/{ws}/pipelines/{slug}/approve   (MANAGER+)
//   reject   POST /api/v1/workspaces/{ws}/pipelines/{slug}/reject    (MANAGER+)
//   disable  POST /api/v1/workspaces/{ws}/pipelines/{slug}/disable   (OWNER/ADMIN)
//   enable   POST /api/v1/workspaces/{ws}/pipelines/{slug}/enable    (OWNER/ADMIN)
//
// cli.CheckError renders the server's RFC 7807 Problem Details (including the
// 409 "routine is awaiting approval" / "routine is disabled" run refusals and
// the 403 role errors) so the user gets a readable message.

// routineGovernanceRoles names who may run each verb, matching the route
// registration in internal/api/router_pipelines.go (roleCreate / roleManage).
var routineGovernanceRoles = map[string]string{
	"approve": "MANAGER, ADMIN or OWNER",
	"reject":  "MANAGER, ADMIN or OWNER",
	"disable": "ADMIN or OWNER",
	"enable":  "ADMIN or OWNER",
}

// routineGovernanceForbidden turns the route middleware's bare "Forbidden"
// into a message that names the role the verb needs. A 403 whose detail says
// something more specific passes through untouched (see isBareForbidden). The
// APIError stays in the chain, so the exit code (4) and the --format json
// error envelope keep their status and detail.
func routineGovernanceForbidden(err error, action string) error {
	var apiErr *cli.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden || !isBareForbidden(apiErr.Detail) {
		return err
	}
	return fmt.Errorf("%w: routine %s needs the %s role in this workspace (or a CLI token whose scopes allow routine changes) — ask a workspace admin", err, action, routineGovernanceRoles[action])
}

// postRoutineGovernance is the shared POST+decode for the four governance
// verbs. action is the URL sub-segment ("approve"/"reject"/...).
func postRoutineGovernance(cmd *cobra.Command, slug, action string) error {
	if err := requireAuth(); err != nil {
		return err
	}
	if err := requireWorkspace(); err != nil {
		return err
	}
	client := newAPIClient()
	ws := client.GetWorkspaceID()
	var body any
	reviewed := ""
	if action == "approve" || action == "enable" {
		// Approve and enable record the routine's http credential steps as
		// approved destinations only for the version and the credentials
		// the caller reviewed (expected_definition_hash and
		// expected_credential_ids). The CLI prints every destination and
		// credential first, and sends them only after --credential-ids
		// (the credentials the caller looked at), --yes or an interactive
		// confirmation (security review 5, finding 4; review 6, finding 3).
		version := 0
		if action == "approve" {
			version, _ = cmd.Flags().GetInt("version")
			if version < 0 || (version == 0 && cmd.Flags().Changed("version")) {
				return errors.New("--version must be 1 or more")
			}
		}
		var review routineReviewed
		var err error
		if version > 0 {
			review.hash, err = routineVersionHash(cmd, client, ws, slug, version)
		} else {
			review, err = routineReview(cmd, client, ws, slug, action)
		}
		if err != nil {
			return err
		}
		reviewed = review.hash
		b := map[string]any{"expected_definition_hash": review.hash}
		if review.credentialIDs != nil {
			b["expected_credential_ids"] = review.credentialIDs
		}
		if version > 0 {
			b["version"] = version
		}
		body = b
	}
	resp, err := client.Post(fmt.Sprintf("/api/v1/workspaces/%s/pipelines/%s/%s", url.PathEscape(ws), url.PathEscape(slug), action), body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if err := cli.CheckError(resp); err != nil {
		return routineGovernanceForbidden(err, action)
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	return resolvedFormatter(cmd).AutoHuman(out, func() {
		status, _ := out["status"].(string)
		if status == "" {
			status = action
		}
		if version, ok := out["approved_version"].(float64); ok {
			fmt.Printf("Routine %s: version %d approved\n", slug, int(version))
		} else {
			fmt.Printf("Routine %s → %s\n", slug, status)
		}
		if cancelled, ok := out["cancelled_runs"].(float64); ok && cancelled > 0 {
			fmt.Printf("  cancelled %d in-flight run(s)\n", int(cancelled))
		}
		if approved, ok := out["credential_destinations_approved"].(bool); ok {
			if approved {
				fmt.Printf("  credential destinations approved for definition %s\n", reviewed)
			} else if hint, _ := out["hint"].(string); hint != "" {
				fmt.Printf("  %s\n", hint)
			}
		}
	})
}

// routineCredentialDestination is one http credential step as the server
// shows it to an approver (GET …/pipelines/{slug} credential_destinations).
type routineCredentialDestination struct {
	StepID          string `json:"step_id" yaml:"step_id"`
	URL             string `json:"url" yaml:"url"`
	Origin          string `json:"origin" yaml:"origin"`
	TemplatedOrigin bool   `json:"templated_origin" yaml:"templated_origin"`
	CredentialType  string `json:"credential_type" yaml:"credential_type"`
	CredentialID    string `json:"credential_id" yaml:"credential_id"`
	CredentialName  string `json:"credential_name" yaml:"credential_name"`
}

// routineReviewed is what approve and enable send as reviewed.
type routineReviewed struct {
	hash          string
	credentialIDs []string // nil when the routine has no credential steps
}

// routineApprovalConfirm asks the caller to confirm the destinations
// printed above. It fails without a terminal; a variable for tests.
var routineApprovalConfirm = func(prompt string) (bool, error) {
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return false, errors.New("stdin is not a terminal")
	}
	return confirmInteractive(prompt), nil
}

// routineReview reads the routine as it is now and returns what approve or
// enable sends: --definition-hash when given, else the current hash, and the
// credential each http credential step would send. When there are such
// steps it prints them (to stderr, so -f json stays clean) and goes on only
// with --credential-ids naming exactly those credentials, --yes or an
// interactive yes: a credential nobody looked at is never approved by
// default. --definition-hash pins the definition, not the credentials a step
// resolves to now, so it does not stand in for that review (security review
// 6, finding 3).
func routineReview(cmd *cobra.Command, client *cli.Client, ws, slug, action string) (routineReviewed, error) {
	resp, err := client.Get(fmt.Sprintf("/api/v1/workspaces/%s/pipelines/%s", url.PathEscape(ws), url.PathEscape(slug)))
	if err != nil {
		return routineReviewed{}, err
	}
	defer resp.Body.Close()
	if err := cli.CheckError(resp); err != nil {
		return routineReviewed{}, fmt.Errorf("load routine %s to review its definition: %w", slug, err)
	}
	var routine struct {
		DefinitionHash         string                         `json:"definition_hash" yaml:"definition_hash"`
		CredentialDestinations []routineCredentialDestination `json:"credential_destinations" yaml:"credential_destinations"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&routine); err != nil {
		return routineReviewed{}, fmt.Errorf("decode routine %s: %w", slug, err)
	}
	out := routineReviewed{hash: routine.DefinitionHash}
	pinned := ""
	if f := cmd.Flags().Lookup("definition-hash"); f != nil {
		pinned = strings.ToLower(strings.TrimSpace(f.Value.String()))
	}
	if pinned != "" {
		out.hash = pinned
	}
	if out.hash == "" {
		return routineReviewed{}, fmt.Errorf("routine %s has no definition hash to review", slug)
	}
	reviewedIDs, idsGiven := routineCredentialIDsFlag(cmd)
	if len(routine.CredentialDestinations) == 0 {
		if idsGiven {
			return routineReviewed{}, fmt.Errorf("routine %s no longer sends any credential; review it again before you %s it", slug, action)
		}
		return out, nil
	}
	w := cmd.ErrOrStderr()
	fmt.Fprintf(w, "Routine %s (definition %s) sends credentials from these http steps; %s approves each destination for the credential shown:\n", slug, routine.DefinitionHash, action)
	out.credentialIDs = make([]string, len(routine.CredentialDestinations))
	for i, d := range routine.CredentialDestinations {
		out.credentialIDs[i] = d.CredentialID
		cred := "no credential of this type yet (not approved)"
		if d.CredentialID != "" {
			cred = fmt.Sprintf("%q (%s, id %s)", d.CredentialName, d.CredentialType, d.CredentialID)
		}
		dest := d.Origin
		if d.TemplatedOrigin {
			dest = "a destination a template chooses"
		}
		fmt.Fprintf(w, "  step %s: %s → %s\n      url %s\n", d.StepID, cred, dest, d.URL)
	}
	printed := routineCredentialIDsArg(out.credentialIDs)
	fmt.Fprintf(w, "To approve exactly these credentials without a prompt: --credential-ids %s\n", printed)
	if idsGiven {
		if routineCredentialIDsArg(reviewedIDs) != printed {
			return routineReviewed{}, fmt.Errorf("the credentials routine %s sends changed since your review: --credential-ids %s, now %s; review the list above and re-run", slug, routineCredentialIDsArg(reviewedIDs), printed)
		}
		return out, nil
	}
	if yes, _ := cmd.Flags().GetBool("yes"); yes {
		return out, nil
	}
	ok, err := routineApprovalConfirm(fmt.Sprintf("Approve these credential destinations and %s %s?", action, slug))
	if err != nil {
		return routineReviewed{}, fmt.Errorf("review the credential destinations above, then re-run with --credential-ids %s (and --definition-hash %s to pin the version) or --yes: %w", printed, routine.DefinitionHash, err)
	}
	if !ok {
		return routineReviewed{}, errors.New("aborted")
	}
	return out, nil
}

// routineVersionHash returns the hash of one stored version, or
// --definition-hash when the caller reviewed it before.
func routineVersionHash(cmd *cobra.Command, client *cli.Client, ws, slug string, version int) (string, error) {
	if pinned, _ := cmd.Flags().GetString("definition-hash"); strings.TrimSpace(pinned) != "" {
		return strings.ToLower(strings.TrimSpace(pinned)), nil
	}
	resp, err := client.Get(fmt.Sprintf("/api/v1/workspaces/%s/pipelines/%s/versions/%d", url.PathEscape(ws), url.PathEscape(slug), version))
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if err := cli.CheckError(resp); err != nil {
		return "", fmt.Errorf("load version %d of routine %s: %w", version, slug, err)
	}
	var v struct {
		DefinitionHash string `json:"definition_hash" yaml:"definition_hash"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		return "", fmt.Errorf("decode version %d of routine %s: %w", version, slug, err)
	}
	return v.DefinitionHash, nil
}

// routineCredentialIDsFlag reads --credential-ids: the credential of each
// http credential step in the order listed, "-" for a step without one.
func routineCredentialIDsFlag(cmd *cobra.Command) ([]string, bool) {
	f := cmd.Flags().Lookup("credential-ids")
	if f == nil {
		return nil, false
	}
	raw := strings.TrimSpace(f.Value.String())
	if raw == "" {
		return nil, false
	}
	ids := strings.Split(raw, ",")
	for i, id := range ids {
		ids[i] = strings.TrimSpace(id)
		if ids[i] == "-" {
			ids[i] = ""
		}
	}
	return ids, true
}

// routineCredentialIDsArg is ids as --credential-ids takes them.
func routineCredentialIDsArg(ids []string) string {
	parts := make([]string, len(ids))
	for i, id := range ids {
		if id == "" {
			id = "-"
		}
		parts[i] = id
	}
	return strings.Join(parts, ",")
}

var routineApproveCmd = &cobra.Command{
	Use:   "approve <slug>",
	Short: "Approve a proposed routine (MANAGER+) — flips it live",
	Long: `Approve a routine that a save left as "proposed" because it added a risk
factor (http/egress, code runtime, credentials, unmet integrations). The routine
becomes active and its inbox review item is resolved.

Needs the MANAGER, ADMIN or OWNER role. A routine that is not awaiting approval
(already active, or disabled) is refused with exit code 5; use "routine enable"
to lift a disable.

An OWNER or ADMIN approving also approves the routine's http credential steps
as credential destinations, for the definition approved and the credential
each step sends. The CLI prints every destination and credential first and
asks for confirmation. Without a terminal, pass --credential-ids with the ids
it printed (the credentials you reviewed; a different list is refused before
anything is sent) or --yes to accept the list as printed. --definition-hash
pins the version you reviewed; it does not approve credentials by itself. A
routine or a credential changed since then is refused with exit code 5.

--version approves one stored version instead, so that a schedule or a webhook
pinned to it may run it. The routine and its status stay as they are.`,
	Example: `  crewship routine approve email-fetch
  crewship routine approve email-fetch --version 3
  crewship routine approve email-fetch --definition-hash 6f1e… --credential-ids cred-vendor
  crewship routine approve email-fetch -f json   # {"slug":"email-fetch","status":"active"}`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return postRoutineGovernance(cmd, args[0], "approve")
	},
}

var routineRejectCmd = &cobra.Command{
	Use:   "reject <slug>",
	Short: "Reject a proposed routine (MANAGER+) — removes it",
	Long: `Reject a routine that is awaiting approval. The proposal is removed and its
inbox review item is resolved.

Needs the MANAGER, ADMIN or OWNER role. Only a "proposed" routine can be
rejected (exit code 5 otherwise); remove a live routine with "routine delete".`,
	Example: `  crewship routine reject email-fetch
  crewship routine reject email-fetch -f json    # {"slug":"email-fetch","status":"rejected"}`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return postRoutineGovernance(cmd, args[0], "reject")
	},
}

var routineDisableCmd = &cobra.Command{
	Use:   "disable <slug>",
	Short: "Disable a routine (OWNER/ADMIN) — airbag: cancels in-flight runs, refuses new ones",
	Long: `Disable a routine: in-flight runs are cancelled and new runs are refused until
an admin runs "routine enable". A later save does not re-enable it.

Needs the ADMIN or OWNER role. The JSON output reports cancelled_runs.`,
	Example: `  crewship routine disable nightly-sweep
  crewship routine disable nightly-sweep -f json  # {"slug":"nightly-sweep","status":"disabled","cancelled_runs":0}`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return postRoutineGovernance(cmd, args[0], "disable")
	},
}

var routineEnableCmd = &cobra.Command{
	Use:   "enable <slug>",
	Short: "Re-enable a disabled routine (OWNER/ADMIN)",
	Long: `Return a routine to "active". Needs the ADMIN or OWNER role.

Enabling also approves the routine's http credential steps as credential
destinations, for the definition enabled and the credential each step sends.
The CLI prints every destination and credential first and asks for
confirmation. Without a terminal, pass --credential-ids with the ids it
printed (a different list is refused before anything is sent) or --yes to
accept the list as printed. --definition-hash pins the version you reviewed;
it does not approve credentials by itself. A routine or a credential changed
since then is refused with exit code 5.`,
	Example: `  crewship routine enable nightly-sweep
  crewship routine enable nightly-sweep -f json   # {"slug":"nightly-sweep","status":"active"}`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return postRoutineGovernance(cmd, args[0], "enable")
	},
}

func init() {
	routineApproveCmd.Flags().Int("version", 0, "approve this stored version instead of the proposal")
	for _, c := range []*cobra.Command{routineApproveCmd, routineEnableCmd} {
		c.Flags().String("definition-hash", "", "definition hash of the routine version you reviewed (default: the current one, after confirmation)")
		c.Flags().String("credential-ids", "", "comma-separated credential ids of the http credential steps you reviewed, as printed (\"-\" for a step without one); approves only if they still match")
		c.Flags().BoolP("yes", "y", false, "approve the credential destinations printed without asking")
	}
	pipelineCmd.AddCommand(routineApproveCmd)
	pipelineCmd.AddCommand(routineRejectCmd)
	pipelineCmd.AddCommand(routineDisableCmd)
	pipelineCmd.AddCommand(routineEnableCmd)
}
