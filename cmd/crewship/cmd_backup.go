package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/crewship-ai/crewship/internal/backup"
	"github.com/crewship-ai/crewship/internal/cli"
)

// backupCmd is the root of `crewship backup …`. All backup operations
// are admin-only (OWNER/ADMIN on the workspace) and hit the
// /api/v1/admin/backups endpoints on a running Crewship server.
var backupCmd = &cobra.Command{
	Use:   "backup",
	Short: "Create, list, inspect and restore workspace / crew backups (admin only)",
	Long: `Manage workspace and crew backups. All subcommands require OWNER or
ADMIN role on the workspace; MEMBER and VIEWER roles are refused.

Bundles live under the server's data dir (CREWSHIP_DATA_DIR/backups, or
~/.crewship/backups when that env var is unset) by default and are always
AGE-encrypted, with a passphrase or an age recipient key.

Examples:
  crewship backup create --scope=workspace
  crewship backup create --scope=crew --crew=<slug-or-id>
  crewship backup list
  crewship backup inspect ~/.crewship/backups/crewship-workspace-acme-*.tar.zst
  crewship backup restore ~/.crewship/backups/crewship-workspace-acme-*.tar.zst
  crewship backup delete ~/.crewship/backups/old.tar.zst`,
}

var backupListCmd = &cobra.Command{
	Use:   "list",
	Short: "List backup bundles in the server's default backups directory",
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		client := newAPIClient()
		resp, err := client.Get(backupRoute("/api/v1/admin/backups"))
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		var out struct {
			Data []struct {
				Path          string `json:"path" yaml:"path"`
				FileName      string `json:"file_name" yaml:"file_name"`
				Size          int64  `json:"size_bytes" yaml:"size_bytes"`
				Scope         string `json:"scope" yaml:"scope"`
				Encrypted     bool   `json:"encrypted" yaml:"encrypted"`
				CreatedAt     string `json:"created_at,omitempty" yaml:"created_at,omitempty"`
				FormatVersion int    `json:"format_version,omitempty" yaml:"format_version,omitempty"`
			} `json:"data" yaml:"data"`
		}
		if err := cli.ReadJSON(resp, &out); err != nil {
			return err
		}
		// AutoHuman keeps the hand-crafted table byte-identical for
		// table/quiet/default and routes --format json/yaml/ndjson to
		// the full row data instead of silently rendering the table
		// regardless of --format (#1195).
		return newFormatter().AutoHuman(out.Data, func() {
			if len(out.Data) == 0 {
				fmt.Fprintln(os.Stderr, "No backups found.")
				return
			}
			f := newFormatter()
			headers := []string{"FILE", "SCOPE", "SIZE", "ENCRYPTED", "FORMAT", "CREATED_AT"}
			rows := make([][]string, 0, len(out.Data))
			for _, e := range out.Data {
				rows = append(rows, []string{
					e.FileName,
					e.Scope,
					formatBytes(e.Size),
					yesNo(e.Encrypted),
					fmt.Sprintf("v%d", e.FormatVersion),
					e.CreatedAt,
				})
			}
			f.Table(headers, rows)
		})
	},
}

var backupInspectCmd = &cobra.Command{
	Use:   "inspect <file>",
	Short: "Show the manifest of a backup bundle without decrypting the payload",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		client := newAPIClient()
		// Instance bundles answer on the instance route (the workspace
		// route is a 404 for them).
		resp, err := client.Get(backupRoute("/api/v1/admin/backups/inspect?path=" + encodeQuery(args[0])))
		if tryInstanceBundleRoute(resp, err) {
			resp, err = client.Get("/api/v1/admin/instance/backups/bundles/inspect?path=" + encodeQuery(args[0]))
		}
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		var raw json.RawMessage
		if err := cli.ReadJSON(resp, &raw); err != nil {
			return err
		}
		// Inverse of the usual bug: this used to always print raw JSON no
		// matter what --format said. JSON stays the default (the manifest
		// has always been surfaced this way and scripts may depend on
		// it), but an explicit -f table (or -f quiet) now renders a
		// human-readable summary instead of a JSON dump, and -f
		// yaml/ndjson are honored too (#1195).
		//
		// cli.ResolveFormat collapses an unset --format to the literal
		// string "table" (it's the fallback default for every OTHER
		// command, where unset and explicit -f table mean the same
		// thing). Here they must NOT mean the same thing, so this checks
		// the raw --format value/config default BEFORE resolution to
		// tell "nothing was requested" apart from "table was requested
		// on purpose".
		f := newFormatter()
		requested := flagFormat != ""
		if !requested && cliCfg != nil && cliCfg.Format != "" {
			requested = true
		}
		switch {
		case f.Format == "yaml", f.Format == "ndjson":
			var v interface{}
			if err := json.Unmarshal(raw, &v); err != nil {
				return fmt.Errorf("decode manifest: %w", err)
			}
			if f.Format == "yaml" {
				return f.YAML(v)
			}
			return f.NDJSON(v)
		case requested && (f.Format == "table" || f.Format == "quiet"):
			return printBackupInspectHuman(raw)
		default: // nothing requested at all, or an explicit "json"
			pretty, _ := json.MarshalIndent(raw, "", "  ")
			fmt.Println(string(pretty))
			return nil
		}
	},
}

// printBackupInspectHuman renders a backup manifest as a human-readable
// key/value summary for `backup inspect -f table`. Falls back to the raw
// JSON if the bundle's manifest doesn't decode into the shape this CLI
// knows about (e.g. a newer format_version than this binary supports) —
// better to show something than error out on a read-only inspect.
func printBackupInspectHuman(raw json.RawMessage) error {
	var m backup.Manifest
	// A newer manifest (future FormatVersion, fields this binary doesn't
	// know about yet) can still unmarshal cleanly into the known subset of
	// fields — decode success alone doesn't mean the typed summary below
	// is complete or trustworthy. Check IsCompatible before rendering it;
	// an incompatible manifest falls back to the raw JSON dump, same as a
	// genuine decode failure.
	if err := json.Unmarshal(raw, &m); err != nil || !backup.IsCompatible(m.FormatVersion) {
		pretty, _ := json.MarshalIndent(raw, "", "  ")
		fmt.Println(string(pretty))
		return nil
	}
	pairs := [][]string{
		{"Integrity verified", "no — metadata only; run backup verify"},
		{"Format version", fmt.Sprintf("v%d", m.FormatVersion)},
		{"Crewship version", m.CrewshipVersionAtBackup},
		{"Scope", string(m.Scope)},
	}
	if m.ScopeLevel != "" {
		pairs = append(pairs, []string{"Scope level", string(m.ScopeLevel)})
	}
	pairs = append(pairs,
		[]string{"Created at", m.CreatedAt.Format("2006-01-02 15:04:05 MST")},
		[]string{"Created by", fmt.Sprintf("%s (%s)", m.CreatedBy.Email, m.CreatedBy.Role)},
		[]string{"Source host", fmt.Sprintf("%s (%s)", m.SourceInstance.Hostname, m.SourceInstance.Platform)},
		[]string{"Encrypted", yesNo(m.Encryption.Enabled)},
	)
	if m.Encryption.Enabled && m.Encryption.Algorithm != "" {
		pairs = append(pairs, []string{"Algorithm", m.Encryption.Algorithm})
	}
	if m.Checksums.PayloadSHA256 != "" {
		pairs = append(pairs, []string{"Payload SHA256", truncateLong(m.Checksums.PayloadSHA256, 20)})
	}
	if m.Contents.Workspace != nil {
		pairs = append(pairs, []string{"Workspace", fmt.Sprintf("%s (%s)", m.Contents.Workspace.Name, m.Contents.Workspace.Slug)})
	}
	if len(m.Contents.Crews) > 0 {
		pairs = append(pairs, []string{"Crews", fmt.Sprintf("%d", len(m.Contents.Crews))})
	}
	newFormatter().Detail(pairs)
	return nil
}

var backupStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show active backup locks for the current workspace",
	Long: `Report whether a backup is currently in progress on this
workspace and when its advisory lock expires. Useful when
'backup create' returns 'another backup is already in progress' and
you need to know who acquired the lock (or wait for its TTL).`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		client := newAPIClient()
		resp, err := client.Get(backupRoute("/api/v1/admin/backups/status"))
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		var out struct {
			Held               bool                        `json:"held" yaml:"held"`
			ServiceMaintenance []backup.ServiceMaintenance `json:"service_maintenance" yaml:"service_maintenance"`
			AcquiredBy         string                      `json:"acquired_by,omitempty" yaml:"acquired_by,omitempty"`
			AcquiredAt         string                      `json:"acquired_at,omitempty" yaml:"acquired_at,omitempty"`
			ExpiresAt          string                      `json:"expires_at,omitempty" yaml:"expires_at,omitempty"`
			WorkspaceID        string                      `json:"workspace_id,omitempty" yaml:"workspace_id,omitempty"`
		}
		if err := cli.ReadJSON(resp, &out); err != nil {
			return err
		}
		// AutoHuman keeps the hand-crafted table byte-identical for
		// table/quiet/default and routes --format json/yaml/ndjson to
		// the full status payload instead of silently rendering the
		// table (or nothing) regardless of --format (#1195).
		return newFormatter().AutoHuman(out, func() {
			for _, service := range out.ServiceMaintenance {
				fmt.Fprintf(os.Stderr, "Service maintenance: crew=%s operation=%s producer_live=%t; retry the selected backup/restore with --recover-services after prior writers stop.\n", service.CrewSlug, service.Operation, service.ProducerLive)
			}
			if !out.Held {
				fmt.Fprintln(os.Stderr, "No backup in progress on this workspace.")
				return
			}
			f := newFormatter()
			f.Table(
				[]string{"WORKSPACE", "ACQUIRED_BY", "ACQUIRED_AT", "EXPIRES_AT"},
				[][]string{{out.WorkspaceID, out.AcquiredBy, out.AcquiredAt, out.ExpiresAt}},
			)
		})
	},
}

func init() {
	backupCreateCmd.Flags().Bool("recover-services", false, "Retry selected interrupted service snapshots after the previous producer and writer leases expire")
	backupRestoreCmd.Flags().Bool("recover-services", false, "Recover selected interrupted service maintenance after prior producer and writer leases expire")
	backupCreateCmd.Flags().String("scope", "workspace", "Backup scope: workspace | crew")
	backupCreateCmd.Flags().String("crew", "", "Crew slug or ID (required for --scope=crew)")
	backupCreateCmd.Flags().Bool("no-encrypt", false, "Refused: every new backup is encrypted (kept so old scripts get a clear error)")
	backupCreateCmd.Flags().String("passphrase-file", "", "Read passphrase from file instead of prompting")
	backupCreateCmd.Flags().Bool("use-keyring", false, "Store and reuse the passphrase via the local backup keyring (~/.crewship/backup-keyring.enc)")
	backupCreateCmd.Flags().String("recipient", "", "age public key (age1pq1… post-quantum, or classic age1…) for asymmetric encryption")
	backupCreateCmd.Flags().String("output", "", "Override output directory (default: CREWSHIP_DATA_DIR/backups on the server, or ~/.crewship/backups if unset)")

	backupRestoreCmd.Flags().String("as-workspace", "", "Restore the workspace under a new slug")
	backupRestoreCmd.Flags().String("as-crew", "", "Restore the crew under a new slug (scope=crew only)")
	backupRestoreCmd.Flags().Bool("files-only", false,
		"Land ONLY crew container state (workspace, memory, volumes) into the crews this workspace already has, changing no database rows. "+
			"Step 3 of disaster recovery: restore --as-workspace/--as-crew, provision the new crews, then this. "+
			"Permitted only for a workspace that was created by restoring this same bundle.")
	backupRestoreCmd.Flags().String("passphrase-file", "", "Read passphrase from file instead of prompting")
	backupRestoreCmd.Flags().Bool("use-keyring", false, "Read the passphrase from the local backup keyring before prompting")
	backupRestoreCmd.Flags().String("identity", "", "age identity file (AGE-SECRET-KEY-1… or post-quantum AGE-SECRET-KEY-PQ-1…) for a bundle sealed with `backup create --recipient`; the key is sent to the server, which decrypts with it. Mutually exclusive with --passphrase-file and --use-keyring")
	backupRestoreCmd.Flags().Bool("allow-plaintext-legacy", false, "Accept a bundle whose manifest says it is not encrypted. No Crewship release writes such a bundle, so it is refused without this flag: set it only for a legacy development bundle written before encryption was required")
	backupRestoreCmd.Flags().Bool("dry-run", false, "Verify compat, checksum and decryption without applying workspace/crew writes or docker changes (an audit row is still recorded)")
	backupRestoreCmd.Flags().Bool("replace", false, "Wipe existing target rows matching the bundle's workspace (by id OR slug) BEFORE restore. Canonical disaster-recovery path: lands bundle data with original IDs after `dev.sh nuke` or a fresh-instance bootstrap re-took the slug under a new id. Mutually exclusive with --as-workspace / --as-crew.")
	backupRestoreCmd.Flags().Bool("discard-workbooks", false, "With --replace only: acknowledge that the target workspace's workbooks are destroyed. Backups never contain workbooks, so --replace refuses a target holding any workbook unless this is set.")

	backupRotateCmd.Flags().Int("keep-last", 0, "Keep only the N newest bundles (0 disables)")
	backupRotateCmd.Flags().Int("keep-days", 0, "Drop bundles older than N days (0 disables)")
	backupRotateCmd.Flags().Bool("dry-run", false, "List bundles that WOULD be deleted without touching disk")

	backupUnlockCmd.Flags().Bool("force", false, "Skip interactive confirmation (required in non-interactive sessions)")
	backupUnlockCmd.Flags().Bool("yes", false, "Alias for --force — the CLI-wide pre-confirmation convention")

	backupDeleteCmd.Flags().Bool("force", false, "Delete without interactive confirmation (required in non-interactive sessions)")
	backupDeleteCmd.Flags().Bool("yes", false, "Alias for --force — the CLI-wide pre-confirmation convention")

	backupCmd.AddCommand(backupCreateCmd)
	backupCmd.AddCommand(backupListCmd)
	backupCmd.AddCommand(backupInspectCmd)
	backupCmd.AddCommand(backupRestoreCmd)
	backupCmd.AddCommand(backupDeleteCmd)
	backupCmd.AddCommand(backupStatusCmd)
	backupCmd.AddCommand(backupVerifyCmd)
	backupCmd.AddCommand(backupUnlockCmd)
	backupCmd.AddCommand(backupRotateCmd)
}

// readPassphrase reads a passphrase from the given file, or prompts the
// user on stderr if the file path is empty. When confirm is true the
// user types the passphrase twice and mismatches return an error — this
// matches AGE's own CLI conventions and guards against typos on
// create-only flows. Restore accepts a single read.

func readPassphrase(file string, confirm bool) (string, error) {
	if file != "" {
		data, err := os.ReadFile(file)
		if err != nil {
			return "", fmt.Errorf("read passphrase file: %w", err)
		}
		return strings.TrimSpace(string(data)), nil
	}
	// Interactive prompt. We read from os.Stdin (not /dev/tty) since
	// the terminal detection below uses the same FD; scripts that want
	// to supply a passphrase without a TTY should pass --passphrase-file
	// or pipe a single line on stdin (handled immediately below).
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		// Non-interactive environment without --passphrase-file:
		// fall back to a single line from stdin.
		scanner := bufio.NewScanner(os.Stdin)
		if !scanner.Scan() {
			return "", errors.New("no passphrase on stdin")
		}
		return strings.TrimSpace(scanner.Text()), nil
	}
	fmt.Fprint(os.Stderr, "Passphrase: ")
	first, err := term.ReadPassword(fd)
	fmt.Fprintln(os.Stderr)
	if err != nil {
		return "", fmt.Errorf("read passphrase: %w", err)
	}
	if !confirm {
		return string(first), nil
	}
	fmt.Fprint(os.Stderr, "Confirm passphrase: ")
	second, err := term.ReadPassword(fd)
	fmt.Fprintln(os.Stderr)
	if err != nil {
		return "", fmt.Errorf("read confirmation: %w", err)
	}
	if string(first) != string(second) {
		return "", errors.New("passphrases do not match")
	}
	if len(strings.TrimSpace(string(first))) == 0 {
		return "", errors.New("passphrase must not be empty")
	}
	return string(first), nil
}

// --- small formatting helpers kept local to avoid polluting other files.

func formatBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/float64(int64(1)<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/float64(int64(1)<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/float64(int64(1)<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

func truncateLong(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}

// encodeQuery delegates to net/url.QueryEscape. The previous hand-
// rolled escaper missed % and = — a bundle path containing either
// would have produced a malformed ?path= value. QueryEscape handles
// every reserved character the same way application/x-www-form-
// urlencoded expects.
func encodeQuery(s string) string {
	return url.QueryEscape(s)
}

// backupRoute names the workspace on a /api/v1/admin/backups* call
// explicitly, as the --workspace flag or the config gives it (id or slug;
// the server resolves either). An instance admin may act on a workspace
// they are not a member of, which the client's own slug lookup — it lists
// only the caller's workspaces — would refuse before the call is sent.
func backupRoute(path string) string {
	ws := cli.ResolveWorkspace(flagWorkspace, cliCfg)
	if ws == "" {
		return path
	}
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	return path + sep + "workspace_id=" + url.QueryEscape(ws)
}

// tryInstanceBundleRoute reports whether a bundle GET the workspace route
// could not serve should be sent again to the instance route, which
// resolves any catalogued bundle: 404 (no workspace bundle there) or 400 (a
// path outside the workspace backups directory, where an instance run with
// its own output directory writes). An instance bundle belongs to no
// workspace, so the workspace route never finds it; the instance route
// needs an instance admin, which is who holds instance bundles anyway.
//
// The caller sends both requests itself, so each route stays a literal at a
// request call; this only decides, and closes the first response when the
// second is to be sent.
func tryInstanceBundleRoute(resp *http.Response, err error) bool {
	if err != nil || resp == nil || (resp.StatusCode != http.StatusNotFound && resp.StatusCode != http.StatusBadRequest) {
		return false
	}
	_ = resp.Body.Close()
	return true
}
