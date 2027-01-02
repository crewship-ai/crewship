package main

import (
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/spf13/cobra"
)

// auditCmd surfaces the workspace audit log. The server's
// /api/v1/audit endpoint accepts a richer filter set than the older
// CLI exposed — action, entity_type, entity_id, user_id, date range,
// free-text search, and offset paging. Each flag below maps 1:1 to a
// server-side parameter so users get the same expressiveness as the
// admin UI.
//
// --action values are intentionally NOT enumerated in the help text.
// The audit table stores domain verbs (e.g. `agent.run`,
// `workspace.create`, `credential.rotate`) that grow over time;
// listing a stale "create/update/delete" trio in the help would
// misdirect users. Pointing at the server-side enum is more honest.
var auditCmd = &cobra.Command{
	Use:   "audit",
	Short: "View audit logs",
	Long: `View audit logs for the workspace.

Filters mirror the server-side /api/v1/audit query params:
  --action          Domain verb (agent.run, workspace.create, …)
  --source          Which trail: workspace (default) · crews · credentials · keeper
  --entity-type     Entity kind (AGENT, BACKUP, CREDENTIAL, …)
  --entity-id       Narrow to a specific entity row
  --user            User ID (or a member's email, resolved for you) who performed the action
  --since/--until   Date range (RFC3339 or 1h/24h/7d duration)
  --search          Free-text across action, entity_type, user email/name
  --page            Pagination (--lines per page)

Examples:
  crewship audit
  crewship audit --action agent.run --lines 100
  crewship audit --entity-type CREDENTIAL --since 24h
  crewship audit --source keeper --lines 100
  crewship audit --search rotate --until 2026-05-01T00:00:00Z
  crewship audit --user u_abc123 --page 2`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}

		client := newAPIClient()

		lines, _ := cmd.Flags().GetInt("lines")
		action, _ := cmd.Flags().GetString("action")
		entityType, _ := cmd.Flags().GetString("entity-type")
		entityID, _ := cmd.Flags().GetString("entity-id")
		userID, _ := cmd.Flags().GetString("user")
		since, _ := cmd.Flags().GetString("since")
		until, _ := cmd.Flags().GetString("until")
		search, _ := cmd.Flags().GetString("search")
		page, _ := cmd.Flags().GetInt("page")
		source, _ := cmd.Flags().GetString("source")

		q := url.Values{}
		if source != "" {
			q.Set("source", source)
		}
		q.Set("limit", fmt.Sprintf("%d", lines))
		if page > 0 {
			q.Set("page", fmt.Sprintf("%d", page))
		}
		if action != "" {
			q.Set("action", action)
		}
		if entityType != "" {
			q.Set("entity_type", entityType)
		}
		if entityID != "" {
			q.Set("entity_id", entityID)
		}
		if userID != "" {
			resolvedUserID, err := resolveAuditUserID(client, client.GetWorkspaceID(), userID)
			if err != nil {
				return err
			}
			q.Set("user_id", resolvedUserID)
		}
		// Accept the same flexible since/until syntax journal uses so the
		// surface is uniform — RFC3339 passthrough plus 1h/24h/7d sugar.
		if since != "" {
			t, err := parseSince(since)
			if err != nil {
				return fmt.Errorf("bad --since: %w", err)
			}
			q.Set("date_from", t.Format(time.RFC3339))
		}
		if until != "" {
			t, err := parseSince(until)
			if err != nil {
				return fmt.Errorf("bad --until: %w", err)
			}
			q.Set("date_to", t.Format(time.RFC3339))
		}
		if search != "" {
			q.Set("search", search)
		}

		path := "/api/v1/audit?" + q.Encode()

		resp, err := client.Get(path)
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}

		// Field tags carry explicit yaml:"..." matching each json:"..." tag —
		// gopkg.in/yaml.v3 does NOT fall back to a json tag when no yaml
		// tag is present, it lowercases the raw Go field name instead
		// (EntityType -> "entitytype" rather than "entity_type"). Without
		// the yaml tag, --format yaml and --format json return the same
		// data under different key casing (#1211).
		var result struct {
			Data []struct {
				ID         string  `json:"id" yaml:"id"`
				Action     string  `json:"action" yaml:"action"`
				EntityType string  `json:"entity_type" yaml:"entity_type"`
				EntityID   *string `json:"entity_id" yaml:"entity_id"`
				// EntityName is what the row touched, resolved server-side.
				// Without it the table prints an id fragment, which does not
				// distinguish deleting Riley from deleting Sam.
				EntityName *string `json:"entity_name" yaml:"entity_name"`
				UserEmail  *string `json:"user_email" yaml:"user_email"`
				// Metadata is the row's content-free context, e.g. which agent
				// and run acted for the user on an artifact (#5317).
				Metadata  *string `json:"metadata,omitempty" yaml:"metadata,omitempty"`
				CreatedAt string  `json:"created_at" yaml:"created_at"`
			} `json:"data" yaml:"data"`
			Pagination *historyPage `json:"pagination" yaml:"pagination"`
		}
		if err := readListJSON(resp, &result, "data"); err != nil {
			return err
		}

		result.Pagination.hint(page)
		f := newFormatter()
		headers := []string{"TIME", "ACTION", "ENTITY", "NAME", "USER"}
		var rows [][]string
		for _, a := range result.Data {
			ts := a.CreatedAt
			if t, err := time.Parse(time.RFC3339Nano, a.CreatedAt); err == nil {
				ts = t.Format("2006-01-02 15:04:05")
			}
			// Prefer the name; fall back to the id when the target has none
			// (a backup path, a hard-deleted row).
			entity := "-"
			if a.EntityName != nil && strings.TrimSpace(*a.EntityName) != "" {
				entity = *a.EntityName
			} else if a.EntityID != nil {
				entity = truncateEntityID(*a.EntityID, 32)
			}
			user := "-"
			if a.UserEmail != nil {
				user = *a.UserEmail
			}
			rows = append(rows, []string{ts, a.Action, a.EntityType, entity, user})
		}
		return f.Auto(result.Data, headers, rows)
	},
}

// resolveAuditUserID validates/normalizes the --user flag value into a
// real user ID before it's sent to the server. #1207: the flag's own help
// text says it wants a user ID, but a wrong-shaped value (most commonly an
// email — the only user identifier surfaced anywhere else in the CLI;
// audit rows carry user_email, never user_id, and `crewship whoami`
// doesn't show the ID either) used to be forwarded straight through and
// silently come back with zero rows, indistinguishable from "this user
// has no audit history".
//
// A CUID-shaped value passes through unchanged (the fast, common case
// once a caller already has the ID — e.g. from a previous `--format
// json` audit query). An email-shaped value is resolved against the
// workspace member roster, the same list `crewship workspace member
// list` reads, so the natural "I only know their email" case just
// works. Anything else — or an email with no matching member — is a
// clear, immediate error instead of a silent empty result.
func resolveAuditUserID(client *cli.Client, workspaceID, raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if looksLikeCUID(raw) {
		return raw, nil
	}
	if strings.Contains(raw, "@") {
		id, err := findWorkspaceMemberUserIDByEmail(client, workspaceID, raw)
		if err != nil {
			return "", fmt.Errorf("--user %q: resolve email to user ID: %w", raw, err)
		}
		if id == "" {
			return "", fmt.Errorf("--user %q: no workspace member with this email", raw)
		}
		return id, nil
	}
	return "", fmt.Errorf("--user must be a user ID (a cuid — see `crewship workspace member list`) or a member's email; got %q", raw)
}

// findWorkspaceMemberUserIDByEmail looks up a workspace member's user ID
// by email against the regular (non-admin-gated) members endpoint, so
// `crewship audit --user <email>` works for any member, not just
// OWNER/ADMIN callers.
func findWorkspaceMemberUserIDByEmail(client *cli.Client, workspaceID, email string) (string, error) {
	resp, err := client.Get("/api/v1/workspaces/" + workspaceID + "/members")
	if err != nil {
		return "", err
	}
	if err := cli.CheckError(resp); err != nil {
		return "", err
	}
	// workspaceMemberRow reads the nested `user` the server actually sends,
	// with the flat fields as a fallback — see its doc comment.
	var members []workspaceMemberRow
	if err := cli.ReadJSON(resp, &members); err != nil {
		return "", err
	}
	for _, m := range members {
		if strings.EqualFold(m.email(), email) {
			return m.UserID, nil
		}
	}
	return "", nil
}

// truncateEntityID renders an audit ENTITY_ID cell for the table view.
// Most entity IDs are short cuids (~21 chars) and fit under max as-is. But
// backup.* actions record the *full backup file path* as the entity ID
// (see internal/api/backup.go WriteAuditLog calls) — an unbounded value
// that can run well past a table-friendly width. A naive prefix cut like
// the old `entityID[:12]` destroyed the only useful part of a path (the
// filename) and left an unhelpful "/home/ubuntu" behind with no
// truncation marker at all, indistinguishable from a complete value.
//
// When truncation is unavoidable, keep the tail — for a path that's the
// filename; for an ID it's the disambiguating suffix — and always prefix
// with "…" so the value is never mistaken for the whole thing. (#1199)
func truncateEntityID(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	if max <= 1 {
		return "…"
	}
	return "…" + string(r[len(r)-(max-1):])
}

func init() {
	// Filter flags map 1:1 to /api/v1/audit query params. Names match the
	// admin UI's filter chips so a user clicking through the dashboard can
	// reproduce the same view from the CLI by reading the URL bar.
	// A workspace keeps four audit trails and they answer different
	// questions; the server projects each onto one row shape so this is a
	// switch rather than four commands.
	auditCmd.Flags().String("source", "", "Which trail to read: workspace (default), crews, credentials, keeper")
	auditCmd.Flags().String("action", "", "Filter by action (domain verb, e.g. agent.run, workspace.create)")
	auditCmd.Flags().String("entity-type", "", "Filter by entity type (AGENT, BACKUP, CREDENTIAL, …)")
	auditCmd.Flags().String("entity-id", "", "Filter by entity ID")
	auditCmd.Flags().String("user", "", "Filter by user ID (or a member's email) who performed the action")
	auditCmd.Flags().String("since", "", "Start of date range (RFC3339 or duration: 1h, 24h, 7d)")
	auditCmd.Flags().String("until", "", "End of date range (RFC3339 or duration)")
	auditCmd.Flags().String("search", "", "Free-text search across action, entity_type, user email/name")
	auditCmd.Flags().Int("page", 0, "Page number (1-based, default unspecified)")
	auditCmd.Flags().Int("lines", 50, "Number of audit entries per page (server caps at 100)")
}
