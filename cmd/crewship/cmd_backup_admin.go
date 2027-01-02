package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/crewship-ai/crewship/internal/cli"
)

// verifyRowCountMismatch mirrors backup.TableRowCountMismatch for CLI JSON
// decode.
type verifyRowCountMismatch struct {
	Table    string `json:"table" yaml:"table"`
	Recorded int    `json:"recorded" yaml:"recorded"`
	Actual   int    `json:"actual" yaml:"actual"`
}

var backupVerifyCmd = &cobra.Command{
	Use:   "verify <file>",
	Short: "Verify a bundle's checksum and, when possible, its row-count completeness",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		client := newAPIClient()
		resp, err := client.Get(backupRoute("/api/v1/admin/backups/verify?path=" + encodeQuery(args[0])))
		if tryInstanceBundleRoute(resp, err) { // an instance bundle
			resp, err = client.Get("/api/v1/admin/instance/backups/bundles/verify?path=" + encodeQuery(args[0]))
		}
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		var out struct {
			Valid                   bool                     `json:"valid" yaml:"valid"`
			SizeBytes               int64                    `json:"size_bytes" yaml:"size_bytes"`
			Error                   string                   `json:"error" yaml:"error"`
			CompletenessChecked     bool                     `json:"completeness_checked" yaml:"completeness_checked"`
			CompletenessSkipReason  string                   `json:"completeness_skip_reason" yaml:"completeness_skip_reason"`
			TableRowCountMismatches []verifyRowCountMismatch `json:"table_row_count_mismatches" yaml:"table_row_count_mismatches"`
			ScopeShortfalls         []struct {
				Table     string `json:"table" yaml:"table"`
				Reachable int    `json:"reachable" yaml:"reachable"`
				Missing   int    `json:"missing" yaml:"missing"`
			} `json:"scope_shortfalls" yaml:"scope_shortfalls"`
		}
		doc, err := readJSONDocument(resp, &out)
		if err != nil {
			return err
		}
		// --format json/yaml/ndjson: the verdict and every field the server
		// sent go to stdout; an invalid bundle still exits non-zero.
		if f := resolvedFormatter(cmd); !f.RoutesToHuman() {
			if err := f.Machine(doc); err != nil {
				return err
			}
			if !out.Valid {
				return fmt.Errorf("bundle verification failed")
			}
			return nil
		}
		if !out.Valid {
			cli.PrintError(fmt.Sprintf("INVALID — %s: %s", args[0], out.Error))
			for _, m := range out.TableRowCountMismatches {
				fmt.Fprintf(os.Stderr, "  %s: manifest recorded %d row(s), payload carries %d\n", m.Table, m.Recorded, m.Actual)
			}
			for _, s := range out.ScopeShortfalls {
				fmt.Fprintf(os.Stderr, "  %s: %d of %d workspace row(s) in the source were not exported\n", s.Table, s.Missing, s.Reachable)
			}
			return fmt.Errorf("bundle verification failed")
		}
		// #2009: Valid=true is integrity, and completeness when it could be
		// checked — but it says nothing at all when it could not be, and
		// that distinction is the whole point of this change. A silent
		// "VALID" here is exactly the bug report this feature fixes.
		switch {
		case out.CompletenessChecked:
			cli.PrintSuccess(fmt.Sprintf("VALID — %s (%s) — payload row counts match the manifest", args[0], formatBytes(out.SizeBytes)))
		case out.CompletenessSkipReason != "":
			cli.PrintSuccess(fmt.Sprintf("VALID — %s (%s) — checksum only", args[0], formatBytes(out.SizeBytes)))
			cli.PrintWarning("Completeness NOT verified: " + out.CompletenessSkipReason)
		default:
			cli.PrintSuccess(fmt.Sprintf("VALID — %s (%s)", args[0], formatBytes(out.SizeBytes)))
		}
		return nil
	},
}

var backupUnlockCmd = &cobra.Command{
	Use:   "unlock",
	Short: "Force-release the advisory backup lock for this workspace",
	Long: `Release a stuck backup lock. Used when a previous backup
crashed or was killed mid-run and its defer-release did not fire.
Without --force this is interactive (stdin y/N prompt); in a
non-interactive session --force is mandatory.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		force := skipConfirm(cmd)
		if !force {
			if !term.IsTerminal(int(os.Stdin.Fd())) {
				return fmt.Errorf("refusing to unlock without --yes (or --force) in a non-interactive session")
			}
			fmt.Fprint(os.Stderr, "Force-release the backup lock for this workspace? [y/N] ")
			reader := bufio.NewReader(os.Stdin)
			line, _ := reader.ReadString('\n')
			line = strings.TrimSpace(strings.ToLower(line))
			if line != "y" && line != "yes" {
				fmt.Fprintln(os.Stderr, "Aborted.")
				return nil
			}
		}
		client := newAPIClient()
		resp, err := client.Delete(backupRoute("/api/v1/admin/backups/status"))
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		resp.Body.Close()
		cli.PrintSuccess("Backup lock released.")
		return nil
	},
}

// backupMetricsCmd dumps the in-memory backup counters (created /
// failed totals, duration quantiles, lock-held). Process-lifetime so
// the numbers reset on a restart. Instance-OWNER gated server-side.
var backupMetricsCmd = &cobra.Command{
	Use:   "metrics",
	Short: "Show process-lifetime backup counters (instance owner only)",
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		client := newAPIClient()
		resp, err := client.Get("/api/v1/admin/backups/metrics")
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
		// This command's output has always been the server's document, so
		// JSON stays the default (Machine, not AutoHuman) — nothing that
		// already scrapes it breaks. What changes is that `-f yaml` and
		// `-f ndjson` now do what the global flag's help says instead of
		// being silently ignored.
		//
		// cli.RawJSON rather than a decode into `any`: encoding/json turns
		// every number into a float64 on the way in, so re-encoding rounds
		// anything past 53 bits — and a metrics document is all numbers.
		// RawJSON hands the bytes back verbatim for json/ndjson and decodes
		// through json.Number for yaml.
		return resolvedFormatter(cmd).Machine(cli.RawJSON(raw))
	},
}

// backupDownloadCmd streams a bundle by ID (or full path) from the
// server. Useful for pulling a remote bundle to a local workstation
// before restore. Honours --out for the destination file; without it
// the file is written into the cwd using the server-side basename.
var backupDownloadCmd = &cobra.Command{
	Use:   "download <bundle-path-or-id>",
	Short: "Stream a backup bundle to disk",
	Long: `Download the bundle bytes from the server's backup directory.
The argument is the bundle's full path as returned by 'backup list'.
Sensitive headers (no-store, no-cache) are applied server-side; the
client also disables cache. Writes to the basename in cwd unless --out
points elsewhere.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		client := newAPIClient()
		path := args[0]
		resp, err := client.Get(backupRoute("/api/v1/admin/backups/download?path=" + encodeQuery(path)))
		if tryInstanceBundleRoute(resp, err) { // an instance bundle
			resp, err = client.Get("/api/v1/admin/instance/backups/bundles/download?path=" + encodeQuery(path))
		}
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		defer resp.Body.Close()

		dest, _ := cmd.Flags().GetString("out")
		if dest == "" {
			dest = filepath.Base(path)
		}
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("unexpected backup download HTTP %d", resp.StatusCode)
		}
		force, _ := cmd.Flags().GetBool("force")
		file, err := cli.NewAtomicFile(dest)
		if err != nil {
			return fmt.Errorf("create output: %w", err)
		}
		defer file.Close()
		n, err := io.Copy(file, resp.Body)
		if err != nil {
			return fmt.Errorf("write bundle: %w", err)
		}
		if n == 0 || resp.ContentLength >= 0 && n != resp.ContentLength {
			return fmt.Errorf("incomplete backup bundle")
		}
		if force {
			err = file.Commit()
		} else {
			err = file.CommitIfAbsent()
			if errors.Is(err, os.ErrExist) {
				return fmt.Errorf("%s already exists; pass --force to overwrite", dest)
			}
		}
		if err != nil {
			return err
		}
		f := resolvedFormatter(cmd)
		f.Writer = cmd.OutOrStdout()
		return f.AutoHuman(map[string]any{"path": dest, "bytes": n}, func() {
			cli.PrintSuccess(fmt.Sprintf("Downloaded %s (%s)", dest, formatBytes(n)))
		})
	},
}

// backupSelfTestCmd runs the server-side canary round-trip (collect →
// destroy → restore → verify → cleanup) without touching the on-disk
// bundle layout. Quick way to validate the docker integration after
// upgrading the agent runtime image.
var backupSelfTestCmd = &cobra.Command{
	Use:   "self-test",
	Short: "Run the backup canary round-trip on a crew (admin)",
	Long: `Validates the backup pipeline end-to-end against a crew's
container, without producing a bundle on disk. Requires --crew. Server
returns the canary result with an "ok" boolean and per-stage timing.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		crewArg, _ := cmd.Flags().GetString("crew")
		if crewArg == "" {
			return fmt.Errorf("--crew is required")
		}
		client := newAPIClient()
		crewID, err := resolveCrewID(client, crewArg)
		if err != nil {
			return err
		}
		resp, err := client.Post(backupRoute("/api/v1/admin/backups/self-test"), map[string]string{
			"crew_id": crewID,
		})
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
		// This command's output has always been the server's document, so
		// JSON stays the default (Machine, not AutoHuman) — nothing that
		// already scrapes it breaks. What changes is that `-f yaml` and
		// `-f ndjson` now do what the global flag's help says instead of
		// being silently ignored.
		//
		// cli.RawJSON rather than a decode into `any`: encoding/json turns
		// every number into a float64 on the way in, so re-encoding rounds
		// anything past 53 bits — and a metrics document is all numbers.
		// RawJSON hands the bytes back verbatim for json/ndjson and decodes
		// through json.Number for yaml.
		return resolvedFormatter(cmd).Machine(cli.RawJSON(raw))
	},
}

var backupRotateCmd = &cobra.Command{
	Use:   "rotate",
	Short: "Keep the newest --keep-last bundles (at least one) and apply --keep-days to the rest",
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		keepLast, _ := cmd.Flags().GetInt("keep-last")
		keepDays, _ := cmd.Flags().GetInt("keep-days")
		dryRun, _ := cmd.Flags().GetBool("dry-run")
		if keepLast <= 0 && keepDays <= 0 {
			return fmt.Errorf("at least one of --keep-last or --keep-days must be positive")
		}
		body := map[string]any{
			"keep_last": keepLast,
			"keep_days": keepDays,
			"dry_run":   dryRun,
		}
		client := newAPIClient()
		resp, err := client.Post(backupRoute("/api/v1/admin/backups/rotate"), body)
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		var out struct {
			Deleted []string `json:"deleted" yaml:"deleted"`
			DryRun  bool     `json:"dry_run" yaml:"dry_run"`
		}
		if err := cli.ReadJSON(resp, &out); err != nil {
			return err
		}
		verb := "Deleted"
		if out.DryRun {
			verb = "Would delete"
		}
		if len(out.Deleted) == 0 {
			fmt.Fprintln(os.Stderr, "No bundles matched the retention policy.")
			return nil
		}
		fmt.Fprintf(os.Stderr, "%s %d bundle(s):\n", verb, len(out.Deleted))
		for _, p := range out.Deleted {
			fmt.Fprintln(os.Stderr, "  "+p)
		}
		return nil
	},
}

func init() {
	backupDownloadCmd.Flags().String("out", "", "Output file path (default: basename of source path)")
	backupDownloadCmd.Flags().Bool("force", false, "Overwrite the output file if it already exists")
	backupSelfTestCmd.Flags().String("crew", "", "Crew slug or ID to run the canary round-trip against (required)")

	backupCmd.AddCommand(backupMetricsCmd)
	backupCmd.AddCommand(backupDownloadCmd)
	backupCmd.AddCommand(backupSelfTestCmd)
}
