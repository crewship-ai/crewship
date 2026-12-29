package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/huh"
	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/credprovider"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

var credentialCmd = &cobra.Command{
	Use:     "credential",
	Aliases: []string{"cred"},
	Short:   "Manage credentials",
}

// credRow is a single credential row as rendered by `credential list`.
type credRow struct {
	ID         string `json:"id" yaml:"id"`
	Name       string `json:"name" yaml:"name"`
	Type       string `json:"type" yaml:"type"`
	Provider   string `json:"provider" yaml:"provider"`
	Status     string `json:"status" yaml:"status"`
	AgentCount int    `json:"_count_agent_credentials" yaml:"_count_agent_credentials"`
	// SecurityLevel is the Keeper tier. Listed because it is the property that
	// decides what happens when an agent asks for the credential — at L4 every
	// read becomes a human approval — and it was invisible in every listing, so an
	// operator had no way to notice that a production credential was filed as L1
	// (which, until the create path was fixed, is exactly what happened to
	// anything marked 4).
	SecurityLevel         int     `json:"security_level" yaml:"security_level"`
	FolderID              *string `json:"folder_id" yaml:"folder_id"`
	ReplaceDue            bool    `json:"replace_due" yaml:"replace_due"`
	SecurityLevelLabel    *string `json:"security_level_label" yaml:"security_level_label"`
	CreatedByActorType    *string `json:"created_by_actor_type" yaml:"created_by_actor_type"`
	ProvisionedForService *string `json:"provisioned_for_service" yaml:"provisioned_for_service"`
	// Login is the provider-login object (PRD provider-logins §10.1), present
	// on a PROVIDER_LOGIN row and on a legacy AI_CLI_TOKEN / API_KEY of a
	// model provider. Drives `--kind provider_login`'s table.
	Login *credLogin `json:"login,omitempty" yaml:"login,omitempty"`
}

// credLogin mirrors the API's login object — the fields an operator asks
// about at the terminal. Values never travel here; the shape carries none.
type credLogin struct {
	Mode        string  `json:"mode" yaml:"mode"`
	Provider    string  `json:"provider" yaml:"provider"`
	Plan        *string `json:"plan" yaml:"plan"`
	PlanLabel   *string `json:"plan_label" yaml:"plan_label"`
	OwnerUserID *string `json:"owner_user_id" yaml:"owner_user_id"`
	OwnerEmail  *string `json:"owner_email" yaml:"owner_email"`
	ExpiresAt   *string `json:"expires_at" yaml:"expires_at"`
	Refresh     struct {
		Supported bool    `json:"supported" yaml:"supported"`
		Status    string  `json:"status" yaml:"status"`
		LastAt    *string `json:"last_at" yaml:"last_at"`
		NextAt    *string `json:"next_at" yaml:"next_at"`
		Error     *string `json:"error" yaml:"error"`
	} `json:"refresh" yaml:"refresh"`
	Delivery struct {
		Kind   string `json:"kind" yaml:"kind"`
		Target string `json:"target" yaml:"target"`
	} `json:"delivery" yaml:"delivery"`
	PaysFor struct {
		Agents int `json:"agents" yaml:"agents"`
		Crews  int `json:"crews" yaml:"crews"`
	} `json:"pays_for" yaml:"pays_for"`
}

// loginAccessExpired reports whether the login's access token has expired.
// A refresh status of "ok" only means no refresh has failed yet; a login
// imported with an expired token still says "ok" until its first refresh.
func loginAccessExpired(l *credLogin, now time.Time) bool {
	if l == nil || l.ExpiresAt == nil || *l.ExpiresAt == "" {
		return false
	}
	exp, err := time.Parse(time.RFC3339, *l.ExpiresAt)
	return err == nil && !exp.After(now)
}

// loginRefreshSummary is the short refresh state of a login for one-line
// views: an expired access token is said before the refresh status.
func loginRefreshSummary(l *credLogin, now time.Time) string {
	if loginAccessExpired(l, now) {
		if !l.Refresh.Supported || l.Refresh.Status == "needs_relogin" {
			return "access expired, needs a new login"
		}
		return "access expired, refresh " + l.Refresh.Status
	}
	return "refresh " + l.Refresh.Status
}

// loginPairs renders a login object as detail rows, appended to a
// credential's or an agent's detail view.
func loginPairs(l *credLogin) [][]string {
	if l == nil {
		return nil
	}
	str := func(p *string, fallback string) string {
		if p == nil || *p == "" {
			return fallback
		}
		return *p
	}
	refresh := l.Refresh.Status
	if !l.Refresh.Supported {
		refresh = "not supported (" + l.Mode + ")"
	} else {
		if l.Refresh.LastAt != nil {
			refresh += ", last " + *l.Refresh.LastAt
		}
		if l.Refresh.NextAt != nil {
			refresh += ", next " + *l.Refresh.NextAt
		}
	}
	if l.Refresh.Error != nil && *l.Refresh.Error != "" {
		refresh += " — " + *l.Refresh.Error
	}
	expires := str(l.ExpiresAt, "unknown / never")
	if loginAccessExpired(l, time.Now()) {
		expires += " (access token expired)"
	}
	return [][]string{
		{"Mode", l.Mode},
		{"Plan", str(l.PlanLabel, str(l.Plan, "—"))},
		{"Owner", str(l.OwnerEmail, str(l.OwnerUserID, "—"))},
		{"Expires", expires},
		{"Refresh", refresh},
		{"Delivery", l.Delivery.Kind + " " + l.Delivery.Target},
		{"Pays for", fmt.Sprintf("%d agents, %d crews", l.PaysFor.Agents, l.PaysFor.Crews)},
	}
}

// decodeCredentialListPage tolerates BOTH the legacy bare-array response and
// the paginated {credentials, next_cursor} envelope (#1033), so the command
// works against any server version.
func decodeCredentialListPage(raw []byte) ([]credRow, *string, error) {
	if _, err := listValue(raw, "", "credentials"); err != nil {
		return nil, nil, err
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && trimmed[0] == '[' {
		var rows []credRow
		if err := json.Unmarshal(raw, &rows); err != nil {
			return nil, nil, err
		}
		return rows, nil, nil
	}
	var env struct {
		Credentials []credRow `json:"credentials" yaml:"credentials"`
		NextCursor  *string   `json:"next_cursor" yaml:"next_cursor"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, nil, err
	}
	return env.Credentials, env.NextCursor, nil
}

var credListCmd = &cobra.Command{
	Use:   "list",
	Short: "List credentials in the workspace",
	Long: `List credentials in the workspace.

By default one page is returned; pass --all to follow the cursor and fetch
every page. --search and --tag filter server-side.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}

		flags := cmd.Flags()
		search, _ := flags.GetString("search")
		tag, _ := flags.GetString("tag")
		limit, _ := flags.GetInt("limit")
		limitSet := flags.Changed("limit")
		cursor, _ := flags.GetString("cursor")
		all, _ := flags.GetBool("all")
		offset, _ := flags.GetInt("offset")
		offsetSet := flags.Changed("offset")
		kind, _ := flags.GetString("kind")
		if kind != "" && kind != "provider_login" {
			return cli.WithExitCode(fmt.Errorf("--kind must be provider_login (the only kind the server filters on)"), cli.ExitValidation)
		}

		if limitSet && limit <= 0 {
			return fmt.Errorf("--limit must be a positive integer, got %d", limit)
		}
		if offsetSet && offset < 0 {
			return fmt.Errorf("--offset must be zero or more, got %d", offset)
		}
		if offsetSet && (all || cursor != "") {
			return fmt.Errorf("--offset pages by position and cannot be combined with --all or --cursor")
		}

		client := newAPIClient()
		// --folder narrows to one Vault folder ("none" = unfiled).
		folderFilter := ""
		if ref, _ := flags.GetString("folder"); ref != "" {
			if ref == "none" {
				folderFilter = "none"
			} else {
				id, err := resolveCredentialFolderID(client, ref)
				if err != nil {
					return err
				}
				folderFilter = id
			}
		}
		buildURL := func(cur string) string {
			q := url.Values{}
			// --offset is the one convention every list command shares
			// (#2303): limit/offset on the bare-array path, the window
			// described in X-Total-Count / X-Limit / X-Offset. Without it the
			// command keeps its older cursor mode.
			if offsetSet {
				q.Set("offset", strconv.Itoa(offset))
			} else {
				// paginate=true opts into the cursor envelope; the server still
				// returns a bare array to callers that don't ask, so this is safe.
				q.Set("paginate", "true")
			}
			// Always send an explicit limit. The paginated envelope defaults
			// to 50 server-side, vs. the long-standing bare-array endpoint's
			// 100 — without this, opting into pagination would silently
			// halve the page size for every caller that didn't pass --limit.
			if limitSet {
				q.Set("limit", strconv.Itoa(limit))
			} else {
				q.Set("limit", "100")
			}
			if search != "" {
				q.Set("search", search)
			}
			if tag != "" {
				q.Set("tag", tag)
			}
			if kind != "" {
				q.Set("kind", kind)
			}
			if folderFilter != "" {
				q.Set("folder_id", folderFilter)
			}
			if cur != "" {
				q.Set("cursor", cur)
			}
			return "/api/v1/credentials?" + q.Encode()
		}

		var creds []credRow
		var lastNext *string
		var lastResp *http.Response
		seen := map[string]bool{}
		cur := cursor
		for pageNum := 0; ; pageNum++ {
			if pageNum >= maxListPages {
				return fmt.Errorf("--all stopped after %d pages with more results remaining; no results printed", maxListPages)
			}
			seen[cur] = true
			resp, err := client.Get(buildURL(cur))
			if err != nil {
				return err
			}
			if err := cli.CheckError(resp); err != nil {
				return err
			}
			lastResp = resp
			raw, err := readServerDocument(resp)
			if err != nil {
				return err
			}
			rows, next, err := decodeCredentialListPage(raw)
			if err != nil {
				return err
			}
			if !offsetSet && bytes.HasPrefix(bytes.TrimSpace(raw), []byte("[")) {
				meta := readListMeta(resp)
				if meta.Known && meta.Total > len(rows) && all {
					return fmt.Errorf("server returned only %d of %d credentials without a cursor", len(rows), meta.Total)
				}
				warnListRemainder(meta, len(rows))
			}
			creds = append(creds, rows...)
			lastNext = next
			// Stop after one page unless --all; also stop when there is no
			// next page or the server returned a bare array (next == nil).
			if !all || next == nil || *next == "" {
				break
			}
			if seen[*next] {
				return fmt.Errorf("--all aborted: the server returned the same cursor twice (%q) — no progress", *next)
			}
			cur = *next
		}

		// SOURCE column surfaces who/what owns the row: a literal
		// "user" for the default (operator created via UI / CLI),
		// "system" for v98 AUTO_MANAGED rows minted by the manifest
		// dispatch, "agent" for future per-agent-attributed rows.
		// When a row is tagged with provisioned_for_service we suffix
		// the service slug so operators see *what* the auto-managed
		// row belongs to without a second `crewship credential get`.
		f := newFormatter()
		if kind == "provider_login" {
			// The Providers tab at the terminal: one row per seat, with what
			// distinguishes a login from a secret — mode, plan, owner, expiry,
			// refresh state, and how many agents it pays for.
			headers := []string{"ID", "NAME", "PROVIDER", "MODE", "PLAN", "OWNER", "EXPIRES", "REFRESH", "AGENTS"}
			var rows [][]string
			for _, c := range creds {
				l := c.Login
				if l == nil {
					l = &credLogin{Mode: "—", Provider: c.Provider}
				}
				val := func(p *string) string {
					if p == nil || *p == "" {
						return "—"
					}
					return *p
				}
				refresh := l.Refresh.Status
				if !l.Refresh.Supported {
					refresh = "—"
				}
				if l.Refresh.Error != nil && *l.Refresh.Error != "" {
					refresh += " — " + *l.Refresh.Error
				}
				rows = append(rows, []string{c.ID, c.Name, l.Provider, l.Mode, val(l.PlanLabel), val(l.OwnerEmail), val(l.ExpiresAt), refresh, fmt.Sprintf("%d", l.PaysFor.Agents)})
			}
			if err := f.Auto(creds, headers, rows); err != nil {
				return err
			}
			if !all && lastNext != nil && *lastNext != "" {
				fmt.Fprintf(os.Stderr, "More results available — re-run with --all, or --cursor %s for the next page.\n", *lastNext)
			} else if offsetSet {
				printListFooter(f, readListMeta(lastResp), len(creds))
			}
			return nil
		}
		headers := []string{"ID", "NAME", "TYPE", "TIER", "STATUS", "AGENTS", "SOURCE"}
		var rows [][]string
		for _, c := range creds {
			actor := "user"
			if c.CreatedByActorType != nil && *c.CreatedByActorType != "" {
				actor = *c.CreatedByActorType
			}
			source := actor
			if c.ProvisionedForService != nil && *c.ProvisionedForService != "" {
				source = actor + " (" + *c.ProvisionedForService + ")"
			}
			// TIER replaces PROVIDER in the table: the provider of a credential is
			// on `credential get` and rarely the question, while the tier changes
			// whether an agent can read it at all. Falls back to the bare level for
			// a server that does not send the label.
			tier := fmt.Sprintf("L%d", c.SecurityLevel)
			if c.SecurityLevelLabel != nil && *c.SecurityLevelLabel != "" {
				tier = *c.SecurityLevelLabel
			}
			if c.SecurityLevel == 0 {
				tier = "—"
			}
			rows = append(rows, []string{c.ID, c.Name, c.Type, tier, c.Status, fmt.Sprintf("%d", c.AgentCount), source})
		}
		if err := f.Auto(creds, headers, rows); err != nil {
			return err
		}
		// Hint when more pages exist and the caller didn't ask for --all.
		// To stderr so stdout stays a clean, parseable table.
		if !all && lastNext != nil && *lastNext != "" {
			fmt.Fprintf(os.Stderr, "More results available — re-run with --all, or --cursor %s for the next page.\n", *lastNext)
		} else if offsetSet {
			printListFooter(f, readListMeta(lastResp), len(creds))
		}
		return nil
	},
}

var credGetCmd = &cobra.Command{
	Use:   "get <name-or-id>",
	Short: "Show credential details (value is never displayed)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}

		client := newAPIClient()
		// #1177: getByRef issues ONE request when args[0] is a real CUID (the
		// existence check IS this fetch) instead of verifying then re-GETting
		// the same URL.
		resp, _, err := getByRef(client, "/api/v1/credentials/", args[0], resolveCredentialID)
		if err != nil {
			return err
		}

		var cred struct {
			ID        string     `json:"id" yaml:"id"`
			Name      string     `json:"name" yaml:"name"`
			Type      string     `json:"type" yaml:"type"`
			Provider  string     `json:"provider" yaml:"provider"`
			Status    string     `json:"status" yaml:"status"`
			Scope     string     `json:"scope" yaml:"scope"`
			CreatedAt string     `json:"created_at" yaml:"created_at"`
			CrewID    *string    `json:"crew_id" yaml:"crew_id"`
			Login     *credLogin `json:"login,omitempty" yaml:"login,omitempty"`
			// Vault folder, Keeper tier and the folder's replace-reminder.
			SecurityLevel int     `json:"security_level" yaml:"security_level"`
			FolderID      *string `json:"folder_id" yaml:"folder_id"`
			ReplaceDue    bool    `json:"replace_due" yaml:"replace_due"`
			ReplaceAfter  *string `json:"replace_after" yaml:"replace_after"`
		}
		if err := cli.ReadJSON(resp, &cred); err != nil {
			return err
		}

		f := newFormatter()
		pairs := [][]string{
			{"ID", cred.ID},
			{"Name", cred.Name},
			{"Type", cred.Type},
			{"Provider", cred.Provider},
			{"Status", cred.Status},
			{"Scope", cred.Scope},
			{"Created", cred.CreatedAt},
		}
		// A provider login says who owns the seat, what it pays for and
		// whether the server can keep it alive — rows a secret does not have.
		pairs = append(pairs, loginPairs(cred.Login)...)
		if cred.SecurityLevel > 0 {
			pairs = append(pairs, []string{"Keeper tier", fmt.Sprintf("L%d", cred.SecurityLevel)})
		}
		if cred.FolderID != nil {
			label := *cred.FolderID
			if all, err := listCredentialFolders(client); err == nil {
				for _, fo := range all {
					if fo.ID == *cred.FolderID {
						label = folderPath(all, fo)
					}
				}
			}
			pairs = append(pairs, []string{"Folder", label})
		}
		if cred.ReplaceDue {
			due := "yes"
			if cred.ReplaceAfter != nil {
				due = "yes, since " + *cred.ReplaceAfter
			}
			pairs = append(pairs, []string{"Replace due", due})
		}
		return f.AutoDetail(cred, pairs)
	},
}

func resolveCredentialID(client *cli.Client, nameOrID string) (string, error) {
	if looksLikeCUID(nameOrID) {
		ok, err := cuidExists(client, "/api/v1/credentials/"+nameOrID)
		if err != nil {
			return "", fmt.Errorf("resolve credential: %w", err)
		}
		if ok {
			return nameOrID, nil
		}
		// Miss: nameOrID only looks like a CUID — fall through to the
		// name scan below instead of forwarding a doomed id (#1075).
	}

	resp, err := client.Get("/api/v1/credentials")
	if err != nil {
		return "", fmt.Errorf("resolve credential: %w", err)
	}
	if err := cli.CheckError(resp); err != nil {
		return "", err
	}

	var creds []struct {
		ID   string `json:"id" yaml:"id"`
		Name string `json:"name" yaml:"name"`
	}
	if err := cli.ReadJSON(resp, &creds); err != nil {
		return "", err
	}

	for _, c := range creds {
		if c.Name == nameOrID {
			return c.ID, nil
		}
	}
	return "", cli.NotFoundf("credential %q not found", nameOrID)
}

// testCredentialValue returns (valid, authenticationSupported, errorMessage).
// Structural acceptance is distinct from a successful authentication probe.
// Older responses without supported also cannot substantiate authentication.
func testCredentialValue(client *cli.Client, provider, credType, value string) (bool, bool, string) {
	if credType == "SECRET" || provider == "" || provider == "NONE" {
		return true, false, ""
	}

	body := map[string]interface{}{
		"provider": provider,
		"type":     credType,
		"value":    value,
	}
	resp, err := client.Post("/api/v1/credentials/test", body)
	if err != nil {
		return false, false, "test request failed: " + err.Error()
	}
	defer resp.Body.Close()
	if err := cli.CheckError(resp); err != nil {
		return false, false, "test request failed: " + err.Error()
	}

	var result struct {
		Valid     bool   `json:"valid" yaml:"valid"`
		Supported bool   `json:"supported" yaml:"supported"`
		Error     string `json:"error" yaml:"error"`
	}
	if err := cli.ReadJSON(resp, &result); err != nil {
		return false, false, "failed to read test result"
	}
	return result.Valid, result.Supported, result.Error
}

// confirmInvalidKey prompts the user to confirm saving an invalid credential.
// Uses huh for interactive TTY sessions; falls back to plain stdin read when
// either stdin or stdout is not a TTY. We gate on BOTH: a redirected stdout
// (`crewship credential create ... > out.txt`) would otherwise cause huh to
// write ANSI escape sequences into the target file.
func confirmInvalidKey(errMsg string) bool {
	cli.PrintWarning(fmt.Sprintf("Key validation failed: %s", errMsg))

	// Non-TTY fallback (kept for safety even though caller already checks)
	stdinTTY := term.IsTerminal(int(os.Stdin.Fd()))
	stdoutTTY := term.IsTerminal(int(os.Stdout.Fd()))
	if !stdinTTY || !stdoutTTY {
		fmt.Print("Save anyway? [y/N] ")
		scanner := bufio.NewScanner(os.Stdin)
		if scanner.Scan() {
			answer := strings.TrimSpace(strings.ToLower(scanner.Text()))
			return answer == "y" || answer == "yes"
		}
		return false
	}

	var confirmed bool
	err := huh.NewConfirm().
		Title("Save anyway?").
		Description("The credential value failed provider validation — it may not work in production.").
		Affirmative("Save anyway").
		Negative("Cancel").
		Value(&confirmed).
		Run()
	if err != nil {
		return false
	}
	return confirmed
}

// credRotationsCmd lists the rotation history for a single credential. The
// "audit" tab in the detail Sheet shows the same data; this exposes it to
// scripts that want to verify a rotation actually fired (e.g. after a
// scheduled key-rotation cron).
var credRotationsCmd = &cobra.Command{
	Use:   "rotations <name-or-id>",
	Short: "List rotation history for a credential",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}

		client := newAPIClient()
		credID, err := resolveCredentialID(client, args[0])
		if err != nil {
			return err
		}
		resp, err := client.Get("/api/v1/credentials/" + credID + "/rotations")
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}

		var rotations []struct {
			ID           string  `json:"id" yaml:"id"`
			CredentialID string  `json:"credential_id" yaml:"credential_id"`
			GraceSeconds int     `json:"grace_seconds" yaml:"grace_seconds"`
			RotatedAt    string  `json:"rotated_at" yaml:"rotated_at"`
			ExpiresAt    string  `json:"expires_at" yaml:"expires_at"`
			RotatedBy    string  `json:"rotated_by" yaml:"rotated_by"`
			Status       string  `json:"status" yaml:"status"`
			OldValueGone bool    `json:"old_value_gone" yaml:"old_value_gone"`
			CancelledAt  *string `json:"cancelled_at,omitempty" yaml:"cancelled_at,omitempty"`
		}
		if err := readListJSON(resp, &rotations); err != nil {
			return err
		}

		f := newFormatter()
		headers := []string{"ID", "STATUS", "ROTATED_AT", "EXPIRES_AT", "GRACE_S", "OLD_GONE", "ROTATED_BY"}
		var rows [][]string
		for _, r := range rotations {
			rotatedAt := r.RotatedAt
			if t, err := time.Parse(time.RFC3339, r.RotatedAt); err == nil {
				rotatedAt = t.Format("2006-01-02 15:04:05")
			}
			expiresAt := r.ExpiresAt
			if t, err := time.Parse(time.RFC3339, r.ExpiresAt); err == nil {
				expiresAt = t.Format("2006-01-02 15:04:05")
			}
			rows = append(rows, []string{
				r.ID, r.Status, rotatedAt, expiresAt,
				fmt.Sprintf("%d", r.GraceSeconds),
				yesNo(r.OldValueGone), r.RotatedBy,
			})
		}
		return f.Auto(rotations, headers, rows)
	},
}

// credAuditCmd renders the full credential timeline. Same view the
// detail Sheet's Audit tab uses, exposed for scripts that want to grep
// for ROTATE / TEST / REVOKE events without scraping the UI.
var credAuditCmd = &cobra.Command{
	Use:   "audit <name-or-id>",
	Short: "Show audit timeline for a credential (USE, ROTATE, TEST, REVOKE)",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}

		client := newAPIClient()
		credID, err := resolveCredentialID(client, args[0])
		if err != nil {
			return err
		}
		limit, _ := cmd.Flags().GetInt("limit")
		if limit < 1 || limit > 500 {
			return fmt.Errorf("--limit must be between 1 and 500")
		}
		path := fmt.Sprintf("/api/v1/credentials/%s/audit?limit=%d", url.PathEscape(credID), limit)
		resp, err := client.Get(path)
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}

		var events []struct {
			ID         string         `json:"id" yaml:"id"`
			EventType  string         `json:"event_type" yaml:"event_type"`
			AgentID    *string        `json:"agent_id" yaml:"agent_id"`
			IPAddress  *string        `json:"ip_address" yaml:"ip_address"`
			Metadata   map[string]any `json:"metadata" yaml:"metadata"`
			OccurredAt string         `json:"occurred_at" yaml:"occurred_at"`
			// Who did it, resolved by the server. The AGENT column only ever
			// held the agent_id column, so a rotation or a reveal — the events
			// an incident responder cares about most — showed "-" for the
			// person who did it.
			ActorKind string `json:"actor_kind" yaml:"actor_kind"`
			ActorID   string `json:"actor_id" yaml:"actor_id"`
			ActorName string `json:"actor_name" yaml:"actor_name"`
		}
		if err := readListJSON(resp, &events); err != nil {
			return err
		}

		warnHistoryLimit(len(events), limit, 500)
		f := newFormatter()
		headers := []string{"TIME", "EVENT", "ACTOR", "WHO", "IP"}
		var rows [][]string
		for _, e := range events {
			ts := e.OccurredAt
			if t, err := time.Parse(time.RFC3339Nano, e.OccurredAt); err == nil {
				ts = t.Format("2006-01-02 15:04:05")
			} else if t, err := time.Parse(time.RFC3339, e.OccurredAt); err == nil {
				ts = t.Format("2006-01-02 15:04:05")
			}
			kind := e.ActorKind
			if kind == "" && e.AgentID != nil && *e.AgentID != "" {
				// An older server sends no actor block; the agent_id column is
				// the one attribution that predates it.
				kind = "agent"
			}
			if kind == "" {
				kind = "system"
			}
			// The name where we have one, the id where we do not. A deleted
			// agent still did the thing, and its id is the only handle left.
			who := e.ActorName
			if who == "" {
				who = e.ActorID
			}
			if who == "" && e.AgentID != nil {
				who = *e.AgentID
			}
			if who == "" {
				who = "-"
			}
			ip := "-"
			if e.IPAddress != nil && *e.IPAddress != "" {
				ip = *e.IPAddress
			}
			rows = append(rows, []string{ts, e.EventType, kind, who, ip})
		}
		return f.Auto(events, headers, rows)
	},
}

// credTestStoredCmd validates an already-saved credential by ID/name
// against the provider API. This is distinct from `credential test`,
// which validates a value the caller types on the command line *before*
// it is saved — the existing pre-save flow.
var credTestStoredCmd = &cobra.Command{
	Use:   "test-stored <name-or-id>",
	Short: "Test a saved credential by ID/name against the provider API",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}

		client := newAPIClient()
		credID, err := resolveCredentialID(client, args[0])
		if err != nil {
			return err
		}
		resp, err := client.Post("/api/v1/credentials/"+credID+"/test", nil)
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}

		var result struct {
			Valid     bool   `json:"valid" yaml:"valid"`
			Status    int    `json:"status" yaml:"status"`
			Error     string `json:"error" yaml:"error"`
			Supported bool   `json:"supported" yaml:"supported"`
		}
		if err := cli.ReadJSON(resp, &result); err != nil {
			return err
		}
		// A provider with no upstream probe comes back valid:true — nothing
		// failed, because nothing was attempted. Reporting that as "is valid"
		// answers the one question this command exists to answer with a result
		// it never obtained. Say what actually happened instead; it is not an
		// error, so exit 0 and let scripts carry on.
		//
		// Gate on valid too, not on supported alone: a real failure must stay a
		// failure even when `supported` is absent — an older server predating
		// the field would otherwise have every expired key reported as merely
		// unchecked. Absent field against a passing probe degrades the other
		// way, to "not checked", which is the safe direction: never a false
		// green.
		if result.Valid && !result.Supported {
			reason := result.Error
			if reason == "" {
				reason = "Crewship has no upstream probe for this provider"
			}
			cli.PrintWarning(fmt.Sprintf(
				"Credential %s was not checked — %s. It is stored and will be delivered to agents as configured.",
				args[0], reason))
			return nil
		}
		if result.Valid {
			cli.PrintSuccess(fmt.Sprintf("Credential %s is valid.", args[0]))
			return nil
		}
		msg := result.Error
		if msg == "" {
			msg = "validation failed"
		}
		return fmt.Errorf("credential invalid: %s", msg)
	},
}

// credDefaultEnvVarCmd looks up the conventional env var name for a
// CLI tool provider (GH_TOKEN, GITLAB_TOKEN, VERCEL_TOKEN, …). Useful
// when scripting `credential assign` and you don't want to memorise
// every provider's convention.
var credDefaultEnvVarCmd = &cobra.Command{
	Use:   "default-env-var [provider]",
	Short: "Print the conventional env var name for a provider (GH_TOKEN, GITLAB_TOKEN, ...)",
	Example: `  crewship credential default-env-var GITHUB
  crewship credential default-env-var OPENAI
  crewship credential default-env-var --provider GITLAB`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		// #1083: the route is now workspace-scoped (wsCtx) for uniformity
		// with the rest of the credentials surface, so a workspace must be
		// selected even though the response carries no tenant data.
		if err := requireWorkspace(); err != nil {
			return err
		}
		provider, _ := cmd.Flags().GetString("provider")
		if len(args) == 1 {
			if provider != "" && !strings.EqualFold(provider, args[0]) {
				return fmt.Errorf("provider given twice: %q and --provider %q", args[0], provider)
			}
			provider = args[0]
		}
		if provider == "" {
			return fmt.Errorf("name a provider: crewship credential default-env-var OPENAI")
		}

		client := newAPIClient()
		resp, err := client.Get("/api/v1/credentials/default-env-var?provider=" + url.QueryEscape(provider))
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		var result struct {
			EnvVar string `json:"env_var" yaml:"env_var"`
		}
		if err := cli.ReadJSON(resp, &result); err != nil {
			return err
		}
		if result.EnvVar == "" {
			return fmt.Errorf("no default env var for provider %q", provider)
		}
		fmt.Println(result.EnvVar)
		return nil
	},
}

// credRefreshCmd forces a provider-login refresh now (PRD provider-logins
// §10.3): the server renews the access token from the sealed refresh token
// it keeps, re-renders the file into running containers, and reports the
// login's new state. 409 while another refresh is in flight.
var credRefreshCmd = &cobra.Command{
	Use:   "refresh <name-or-id>",
	Short: "Refresh a configured provider login's access token now",
	Long: `Refresh a provider login's access token now.

Only a subscription login with a stored refresh token and a configured
provider refresh flow can be refreshed. A setup-token and an API key have no
refresh flow. Google imports additionally require matching server OAuth
client configuration. The server refreshes eligible logins before expiry
and checks freshness at run start, using provider-specific windows.
This command forces a refresh, e.g. after the login was marked
needs_relogin and re-imported.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		client := newAPIClient()
		credID, err := resolveCredentialID(client, args[0])
		if err != nil {
			return err
		}
		resp, err := client.Post("/api/v1/credentials/"+credID+"/refresh", map[string]any{})
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		var out struct {
			Login *credLogin `json:"login" yaml:"login"`
		}
		if err := cli.ReadJSON(resp, &out); err != nil {
			return err
		}
		f := newFormatter()
		cli.PrintSuccess("Login refreshed: " + credID)
		return f.AutoDetail(out, loginPairs(out.Login))
	},
}

func init() {
	credListCmd.Flags().String("kind", "", "Only provider logins (kind=provider_login): seats that pay for a model, shown with mode, plan, owner, expiry and refresh state")
	credListCmd.Flags().Int("limit", 0, "Page size (1-500; enables cursor pagination)")
	credListCmd.Flags().String("cursor", "", "Opaque cursor from a previous page's output")
	credListCmd.Flags().String("search", "", "Filter by a substring of the name or description (server-side)")
	credListCmd.Flags().String("folder", "", "Only credentials in this Vault folder (name, Parent/Child path or id); \"none\" lists the unfiled ones")
	credListCmd.Flags().String("tag", "", "Filter to credentials carrying this exact tag (server-side)")
	credListCmd.Flags().Bool("all", false, "Fetch every page by following the cursor")
	credListCmd.Flags().Int("offset", 0, "Rows to skip before the first one shown (positional paging; not with --all/--cursor)")

	credCreateCmd.Flags().String("name", "", "Credential name (required)")
	credCreateCmd.Flags().String("type", "", "Type: SECRET|GENERIC_SECRET|CLI_TOKEN|USERPASS|SSH_KEY|CERTIFICATE|API_KEY|AI_CLI_TOKEN|PROVIDER_LOGIN|OAUTH2|ENDPOINT_URL (required)")
	credCreateCmd.Flags().String("provider", "", "Provider: "+credprovider.ProvidersHelp())
	credCreateCmd.Flags().String("username", "", "Username for USERPASS credentials (required for that type)")
	credCreateCmd.Flags().Bool("password-stdin", false, "Read the USERPASS password from stdin verbatim; never put passwords in command arguments")
	credCreateCmd.Flags().String("value", "", "Credential value — the URL for ENDPOINT_URL (visible in process list, prefer --value-stdin)")
	credCreateCmd.Flags().Bool("value-stdin", false, "Read value from stdin (secure)")
	credCreateCmd.Flags().String("from-file", "", "Read the value from a file — the whole ~/.codex/auth.json for a ChatGPT login (--type PROVIDER_LOGIN --provider OPENAI)")
	credCreateCmd.Flags().String("mode", "", "PROVIDER_LOGIN only: subscription (a seat: Claude setup-token, ChatGPT auth.json) or api_key (a metered key). Inferred from the value when omitted")
	credCreateCmd.Flags().String("base-url", "", "Endpoint this provider is reached at — required for a provider whose upstream comes from the credential (OPENAI_COMPAT), rejected for every other. Stored with the key as one object and delivered to the sidecar, never to the agent's environment")
	credCreateCmd.Flags().String("auth-token", "", "Bearer token sent to the endpoint (Authorization: Bearer …); stored encrypted, never displayed. For --type ENDPOINT_URL, or with --base-url. Prefer --auth-token-stdin: an argument is visible to anything that can read the process table")
	credCreateCmd.Flags().Bool("auth-token-stdin", false, "Read the endpoint bearer token from stdin instead of --auth-token, so it never appears in argv")
	credCreateCmd.Flags().StringArray("header", nil, "Extra request header KEY=VALUE (repeatable; use for Basic/custom-header endpoints). For --type ENDPOINT_URL, or with --base-url")
	credCreateCmd.Flags().String("env-var-name", "", "Not stored: name the variable when you assign the credential (crewship credential assign --env-var-name). A crew share is delivered under the credential's name")
	credCreateCmd.Flags().String("account-label", "", "Which account/instance this credential is for (e.g. \"work\", or a forge host like \"ghe.acme.internal\" — git links match a credential by host)")
	credCreateCmd.Flags().Int("security-level", 0, "Keeper credential tier — "+securityLevelHelp()+" (0 = leave at the server default). L4 requires a human to approve every read unless the instance sets a lower escalate-from floor (keeper config).")
	credCreateCmd.Flags().StringSlice("crews", nil, "Crew slugs or IDs to scope this credential to (repeatable/comma-separated); sets scope=CREW. Omit for a workspace-wide credential")
	credCreateCmd.Flags().String("scope", "", "Visibility scope: WORKSPACE (default) or CREW. Usually inferred from --crews; set explicitly to override")
	// OAuth app fields (--type OAUTH2). The row is created empty and PENDING;
	// `crewship oauth connect` is what puts tokens in it. See cmd_oauth.go.
	credCreateCmd.Flags().String("oauth-provider", "", "Fill the OAuth endpoints from the built-in catalogue (see `crewship oauth providers`); --type OAUTH2 only")
	credCreateCmd.Flags().String("oauth-client-id", "", "OAuth app client ID, required for --type OAUTH2")
	credCreateCmd.Flags().String("oauth-client-secret", "", "OAuth app client secret; stored encrypted. Omit for a public (PKCE-only) client. Prefer --oauth-client-secret-stdin: an argument is visible to anything that can read the process table")
	credCreateCmd.Flags().Bool("oauth-client-secret-stdin", false, "Read the OAuth app client secret from stdin instead of --oauth-client-secret, so it never appears in argv")
	credCreateCmd.Flags().String("oauth-auth-url", "", "Authorization endpoint; overrides --oauth-provider, and required without it")
	credCreateCmd.Flags().String("oauth-token-url", "", "Token endpoint; overrides --oauth-provider, and required without it")
	credCreateCmd.Flags().String("oauth-scopes", "", "Space-separated scopes to request; defaults to the catalogue's for --oauth-provider")

	credCreateCmd.Flags().String("folder", "", "File the credential in this Vault folder (name, Parent/Child path or id)")
	credUpdateCmd.Flags().String("folder", "", "Move the credential to this Vault folder; pass an empty value to take it out of its folder. Moving into or out of a folder with a reveal policy or tier floor needs OWNER or ADMIN")
	credUpdateCmd.Flags().String("username", "", "Replace the USERPASS username identifier")
	credUpdateCmd.Flags().Bool("password-stdin", false, "Read a USERPASS password from stdin verbatim")
	credUpdateCmd.Flags().String("name", "", "Credential name")
	credUpdateCmd.Flags().String("value", "", "New value")
	credUpdateCmd.Flags().Bool("value-stdin", false, "Read value from stdin")
	credUpdateCmd.Flags().String("account-label", "", "Which account/instance this credential is for; pass an empty value to clear it")
	credUpdateCmd.Flags().Int("security-level", 0, "Keeper credential tier — "+securityLevelHelp()+". L4 requires a human to approve every read unless the instance sets a lower escalate-from floor (keeper config).")
	credUpdateCmd.Flags().StringSlice("crews", nil, "Replace the crew scoping with these crew slugs or IDs (repeatable/comma-separated); pass an empty value to clear crews and make it workspace-wide")
	credUpdateCmd.Flags().String("scope", "", "Visibility scope: WORKSPACE or CREW. Usually inferred from --crews; set explicitly to override")

	credAssignCmd.Flags().String("env-var-name", "", "Environment variable the agent reads it from. Optional for a provider login or a model API key: the provider decides it (see `crewship credential default-env-var <provider>`)")
	credAssignCmd.Flags().Int("priority", 0, "Priority (1-10)")
	credAssignCmd.Flags().String("ttl", "", "Issue a short-lived lease instead of a standing grant, e.g. 30m, 2h, 24h (max 30d). The grant is refused at injection time once it expires.")

	credDeleteCmd.Flags().BoolP("yes", "y", false, "Skip confirmation")

	credTestCmd.Flags().String("provider", "", "Provider: "+credprovider.ProvidersHelp()+" (required)")
	credTestCmd.Flags().String("type", "", "Type: API_KEY|AI_CLI_TOKEN|SECRET|CLI_TOKEN")
	credTestCmd.Flags().String("value", "", "Credential value to test")
	credTestCmd.Flags().Bool("value-stdin", false, "Read value from stdin")

	credAuditCmd.Flags().Int("limit", 50, "Max audit events to return (1-500)")
	credDefaultEnvVarCmd.Flags().String("provider", "", "Provider: GITHUB|GITLAB|VERCEL|AWS|KUBERNETES (required)")

	credRotateCmd.Flags().String("value", "", "New credential value — the URL for ENDPOINT_URL (visible in process list, prefer --value-stdin)")
	credRotateCmd.Flags().Bool("password-stdin", false, "Read a USERPASS password from stdin verbatim")
	credRotateCmd.Flags().Bool("value-stdin", false, "Read new value from stdin (secure)")
	credRotateCmd.Flags().String("auth-token", "", "Endpoint-storing credentials only (type ENDPOINT_URL, or a provider whose endpoint comes from the credential): new bearer token, merged over the stored value so the endpoint and headers survive. Prefer --auth-token-stdin: an argument is visible to anything that can read the process table")
	credRotateCmd.Flags().Bool("auth-token-stdin", false, "Read the new bearer token from stdin instead of --auth-token, so it never appears in argv")
	credRotateCmd.Flags().StringArray("header", nil, "Endpoint-storing credentials only: replace the extra request headers, KEY=VALUE (repeatable)")
	credRotateCmd.Flags().Int("grace-seconds", 0, "Grace overlap in seconds (default 24h server-side, max 7d)")
	credRotateCmd.Flags().BoolP("yes", "y", false, "Skip confirmation")

	credRotationCancelCmd.Flags().BoolP("yes", "y", false, "Skip confirmation")

	credentialCmd.AddCommand(credListCmd)
	credentialCmd.AddCommand(credCreateCmd)
	credentialCmd.AddCommand(credGetCmd)
	credentialCmd.AddCommand(credUpdateCmd)
	credentialCmd.AddCommand(credDeleteCmd)
	credentialCmd.AddCommand(credAssignCmd)
	credentialCmd.AddCommand(credUnassignCmd)
	credentialCmd.AddCommand(credTestCmd)
	credentialCmd.AddCommand(credRotateCmd)
	credentialCmd.AddCommand(credRotationsCmd)
	credentialCmd.AddCommand(credRotationCancelCmd)
	credentialCmd.AddCommand(credAuditCmd)
	credentialCmd.AddCommand(credTestStoredCmd)
	credentialCmd.AddCommand(credDefaultEnvVarCmd)
	credentialCmd.AddCommand(credRefreshCmd)
}
