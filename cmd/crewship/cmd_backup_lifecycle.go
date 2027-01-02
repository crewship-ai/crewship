package main

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/crewship-ai/crewship/internal/backup"
	"github.com/crewship-ai/crewship/internal/backup/convert"
	"github.com/crewship-ai/crewship/internal/cli"
)

var backupCreateCmd = &cobra.Command{
	Use:   "create",
	Short: "Create a new backup bundle",
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		scope, _ := cmd.Flags().GetString("scope")
		crewRef, _ := cmd.Flags().GetString("crew")
		noEncrypt, _ := cmd.Flags().GetBool("no-encrypt")
		passphraseFile, _ := cmd.Flags().GetString("passphrase-file")
		recipient, _ := cmd.Flags().GetString("recipient")
		useKeyring, _ := cmd.Flags().GetBool("use-keyring")

		if scope != "workspace" && scope != "crew" {
			return fmt.Errorf("--scope must be 'workspace' or 'crew' (got %q)", scope)
		}
		if scope == "crew" && crewRef == "" {
			return fmt.Errorf("--crew <slug-or-id> is required when --scope=crew")
		}

		// Every new bundle is encrypted: agent home folders inside it can
		// hold credentials the vault never sealed (~/.aws, ~/.ssh, tool
		// logins). The flag stays so an old script gets this answer instead
		// of an unknown-flag error.
		if noEncrypt {
			return fmt.Errorf("--no-encrypt is no longer accepted: every new backup is encrypted, because agent home folders in a bundle can hold credentials (~/.aws, ~/.ssh, tool logins). Use a passphrase (prompt or --passphrase-file) or --recipient")
		}
		// Mutually-exclusive encryption selectors.
		if recipient != "" && passphraseFile != "" {
			return fmt.Errorf("--recipient and --passphrase-file are mutually exclusive")
		}

		var passphrase string
		switch {
		case recipient != "":
			if !strings.HasPrefix(recipient, "age1") {
				return fmt.Errorf("--recipient must be an age1… public key")
			}
			// Recipient is packed into the request body below as its
			// own JSON field; leave passphrase empty.
		default:
			// Keyring lookup short-circuits the prompt when the admin
			// asked for --use-keyring and we have a stored passphrase
			// for this workspace. Wrong keyring content surfaces as a
			// decryption failure during restore — the bundle itself is
			// still written with whatever passphrase the keyring held.
			ws := cli.ResolveWorkspace(flagWorkspace, cliCfg)
			// --use-keyring is an explicit user opt-in; surface
			// init/decrypt/write failures instead of silently degrading
			// to a prompt. The one error we DO swallow is
			// ErrKeyringEntryNotFound — that's the "first use on this
			// workspace" path where a fresh prompt is the correct
			// behaviour.
			var fromKeyring bool
			if useKeyring && passphraseFile == "" {
				kr, err := backup.DefaultKeyring(cmd.Context())
				if err != nil {
					return fmt.Errorf("open backup keyring: %w", err)
				}
				p, err := kr.GetPassphrase(cmd.Context(), ws)
				switch {
				case err == nil:
					passphrase = p
					fromKeyring = true
				case errors.Is(err, backup.ErrKeyringEntryNotFound):
					// fall through to the prompt below
				default:
					return fmt.Errorf("read backup keyring: %w", err)
				}
			}
			if passphrase == "" {
				p, err := readPassphrase(passphraseFile, true /*confirm*/)
				if err != nil {
					return err
				}
				passphrase = p
			}
			// Only persist AFTER the user confirmed a fresh prompt —
			// fromKeyring suppresses the re-write when the passphrase
			// came straight out of the keyring (re-encrypting the same
			// value just burns entropy and churns the file).
			// Store failures are reported as warnings rather than
			// aborting: the bundle is still going to be written, and
			// losing the keyring cache is recoverable at next use.
			if useKeyring && passphraseFile == "" && ws != "" && !fromKeyring {
				kr, err := backup.DefaultKeyring(cmd.Context())
				if err != nil {
					cli.PrintWarning(fmt.Sprintf("Keyring unavailable: %v", err))
				} else if err := kr.StorePassphrase(cmd.Context(), ws, passphrase); err != nil {
					cli.PrintWarning(fmt.Sprintf("Failed to store passphrase in keyring: %v", err))
				}
			}
		}

		// Resolve crew slug → ID if necessary.
		client := newAPIClient()
		var crewID string
		if scope == "crew" {
			var err error
			crewID, err = resolveCrewID(client, crewRef)
			if err != nil {
				return err
			}
		}

		outputDir, _ := cmd.Flags().GetString("output")
		recoverServices, _ := cmd.Flags().GetBool("recover-services")
		body := map[string]any{
			"scope":            scope,
			"crew_id":          crewID,
			"passphrase":       passphrase,
			"recipient":        recipient,
			"output_dir":       outputDir,
			"recover_services": recoverServices,
		}
		// Transport-security pre-flight before the encryption passphrase
		// rides the wire — mirrors cmd_login.go / cmd_setup.go. Blocks on
		// a structurally broken --server, warns on plaintext HTTP to a
		// non-loopback host. Skipped when nothing secret is being sent
		// (--recipient leaves passphrase empty), so a recipient-sealed
		// backup over a plain-HTTP dev box doesn't get a spurious
		// credentials-in-the-clear warning. EffectiveServer (not
		// ResolveServer) so this matches what the client.Post below (via
		// newAPIClient) actually dials — flag > profile > env > config >
		// default (#1146/#1163).
		if passphrase != "" {
			if err := preflightServerURL(cmd.ErrOrStderr(), cli.EffectiveServer(flagServer, flagProfile, cliCfg)); err != nil {
				return err
			}
		}
		resp, err := client.Post(backupRoute("/api/v1/admin/backups"), body)
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		var out struct {
			Path          string                  `json:"path" yaml:"path"`
			Size          int64                   `json:"size_bytes" yaml:"size_bytes"`
			SHA256        string                  `json:"payload_sha256" yaml:"payload_sha256"`
			FormatVersion int                     `json:"format_version" yaml:"format_version"`
			Scope         string                  `json:"scope" yaml:"scope"`
			Encrypted     bool                    `json:"encrypted" yaml:"encrypted"`
			Incomplete    []backup.IncompleteItem `json:"incomplete" yaml:"incomplete"`
			// #2612: provisioned crews whose container was absent from
			// the daemon — the bundle carries their DB rows and none of
			// their files.
			MissingContainerCrews []string `json:"missing_container_crews" yaml:"missing_container_crews"`
		}
		if err := cli.ReadJSON(resp, &out); err != nil {
			return err
		}
		if err := resolvedFormatter(cmd).AutoHuman(out, func() {
			if len(out.Incomplete) == 0 {
				cli.PrintSuccess(fmt.Sprintf("Backup created: %s", out.Path))
			} else {
				cli.PrintWarning(fmt.Sprintf("Backup written with gaps: %s", out.Path))
				for _, gap := range out.Incomplete {
					cli.PrintWarning(fmt.Sprintf("%s ×%d — %s", gap.Kind, gap.Count, gap.Detail))
				}
			}
			if len(out.MissingContainerCrews) > 0 {
				cli.PrintWarning(fmt.Sprintf(
					"Bundle is DB-rows-only for %d crew(s) whose container could not be read: %s.\n"+
						"  Their workspace, memory and volume files are NOT in this bundle. The reason, and what can be done,\n"+
						"  is in each container_missing line of the bundle. An instance backup also holds the /workspace,\n"+
						"  /output and /crew folders of these crews. Do not rely on this bundle alone for disaster recovery.",
					len(out.MissingContainerCrews), strings.Join(out.MissingContainerCrews, ", ")))
			}
			f := resolvedFormatter(cmd)
			headers := []string{"SCOPE", "SIZE", "ENCRYPTED", "FORMAT", "SHA256"}
			rows := [][]string{{
				out.Scope,
				formatBytes(out.Size),
				yesNo(out.Encrypted),
				fmt.Sprintf("v%d", out.FormatVersion),
				truncateLong(out.SHA256, 20),
			}}
			f.Table(headers, rows)
		}); err != nil {
			return err
		}
		if len(out.Incomplete) > 0 {
			return newPartialResultError("backup written with %d gap(s); see the incomplete list", backup.IncompleteCount(out.Incomplete))
		}
		return nil
	},
}

// restoreClamp mirrors backup.SecurityLevelClamp on the wire: one
// credential whose security_level the restore had to rewrite because the
// bundle carried a tier that does not exist (#1603).
type restoreClamp struct {
	CredentialID string `json:"credential_id" yaml:"credential_id"`
	Name         string `json:"name" yaml:"name"`
	From         string `json:"from" yaml:"from"`
	To           int    `json:"to" yaml:"to"`
}

// droppedCol mirrors backup.DroppedColumn on the wire: one column the
// bundle carried that the target schema does not have, and which the
// restore therefore discarded (#2034).
type droppedCol struct {
	Table  string `json:"table" yaml:"table"`
	Column string `json:"column" yaml:"column"`
	Rows   int    `json:"rows" yaml:"rows"`
}

// rowCountMismatch mirrors backup.TableRowCountMismatch on the wire (#2009):
// one table whose row count did not match what the manifest recorded, at
// either the payload level (bundle vs. its own manifest) or the insert
// level (what landed on the target vs. the manifest).
type rowCountMismatch struct {
	Table    string `json:"table" yaml:"table"`
	Recorded int    `json:"recorded" yaml:"recorded"`
	Actual   int    `json:"actual" yaml:"actual"`
}

var backupRestoreCmd = &cobra.Command{
	Use:   "restore <file>",
	Short: "Restore a workspace or crew from a backup bundle",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		asWorkspace, _ := cmd.Flags().GetString("as-workspace")
		asCrew, _ := cmd.Flags().GetString("as-crew")
		replace, _ := cmd.Flags().GetBool("replace")
		if err := backup.PostponedRestore(replace, asWorkspace, asCrew); err != nil {
			return err
		}
		passphraseFile, _ := cmd.Flags().GetString("passphrase-file")
		useKeyring, _ := cmd.Flags().GetBool("use-keyring")
		identityFile, _ := cmd.Flags().GetString("identity")
		identity, err := readRestoreIdentity(identityFile, passphraseFile, useKeyring)
		if err != nil {
			return err
		}

		// In a non-interactive environment without --passphrase-file we
		// let the caller through with an empty passphrase so a legacy
		// unencrypted bundle restores from CI / scripts with
		// --allow-plaintext-legacy. The server will surface a 400 if the
		// bundle turns out to be encrypted and no passphrase was supplied,
		// or if it is unencrypted and the flag is missing — cleaner than
		// "no passphrase on stdin" from us.
		allowPlaintext, _ := cmd.Flags().GetBool("allow-plaintext-legacy")
		var passphrase string
		ws := cli.ResolveWorkspace(flagWorkspace, cliCfg)
		// Mirror the error-propagation policy used during create: the
		// only silent fallback is ErrKeyringEntryNotFound; every other
		// failure aborts so the admin sees the real cause instead of a
		// later "decryption failed" that's hard to diagnose.
		if identity == "" && useKeyring && passphraseFile == "" && ws != "" {
			kr, err := backup.DefaultKeyring(cmd.Context())
			if err != nil {
				return fmt.Errorf("open backup keyring: %w", err)
			}
			p, err := kr.GetPassphrase(cmd.Context(), ws)
			switch {
			case err == nil:
				passphrase = p
			case errors.Is(err, backup.ErrKeyringEntryNotFound):
				// fall through to prompt / stdin
			default:
				return fmt.Errorf("read backup keyring: %w", err)
			}
		}
		if passphrase == "" && identity == "" {
			// --allow-plaintext-legacy without a key names a bundle that
			// needs none: do not prompt for one.
			if passphraseFile == "" && (allowPlaintext || !term.IsTerminal(int(os.Stdin.Fd()))) {
				passphrase = ""
			} else {
				p, err := readPassphrase(passphraseFile, false /*no confirm*/)
				if err != nil {
					return err
				}
				passphrase = p
			}
		}

		dryRun, _ := cmd.Flags().GetBool("dry-run")
		recoverServices, _ := cmd.Flags().GetBool("recover-services")
		discardWorkbooks, _ := cmd.Flags().GetBool("discard-workbooks")
		if discardWorkbooks && !replace {
			return fmt.Errorf("--discard-workbooks applies only to --replace")
		}
		filesOnly, _ := cmd.Flags().GetBool("files-only")
		if filesOnly && (asWorkspace != "" || asCrew != "" || replace) {
			return fmt.Errorf("--files-only cannot be combined with --as-workspace, --as-crew or --replace: it lands container state into crews that already exist")
		}
		body := map[string]any{
			"path":             args[0],
			"passphrase":       passphrase,
			"as_workspace":     asWorkspace,
			"as_crew":          asCrew,
			"replace":          replace,
			"dry_run":          dryRun,
			"files_only":       filesOnly,
			"recover_services": recoverServices,
		}
		if discardWorkbooks {
			body["discard_workbooks"] = true
		}
		if allowPlaintext {
			body["allow_plaintext_legacy"] = true
		}
		if code, _ := cmd.Flags().GetString("confirm-people"); code != "" {
			body["confirm_people"] = code
		}
		if identity != "" {
			body["identity"] = identity
		}
		// The same transport pre-flight create runs before a secret rides
		// the wire: refuse a broken --server, warn on plaintext HTTP to a
		// non-loopback host.
		if passphrase != "" || identity != "" {
			if err := preflightServerURL(cmd.ErrOrStderr(), cli.EffectiveServer(flagServer, flagProfile, cliCfg)); err != nil {
				return err
			}
		}
		client := newAPIClient()
		resp, err := client.Post(backupRoute("/api/v1/admin/backups/restore"), body)
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		var out struct {
			RestoredWs             string         `json:"restored_ws" yaml:"restored_ws"`
			RestoredWorkspaceID    string         `json:"restored_workspace_id" yaml:"restored_workspace_id"`
			CrewsCount             int            `json:"crews_count" yaml:"crews_count"`
			CrewsRestored          int            `json:"crews_restored" yaml:"crews_restored"`
			RowsInserted           int            `json:"rows_inserted" yaml:"rows_inserted"`
			DockerPhaseSkipped     bool           `json:"docker_phase_skipped" yaml:"docker_phase_skipped"`
			DroppedCrewFilesystems []string       `json:"dropped_crew_filesystems" yaml:"dropped_crew_filesystems"`
			SecurityLevelClamped   int            `json:"security_level_clamped" yaml:"security_level_clamped"`
			SecurityLevelClamps    []restoreClamp `json:"security_level_clamps" yaml:"security_level_clamps"`
			ColumnsDropped         int            `json:"columns_dropped" yaml:"columns_dropped"`
			DroppedColumns         []droppedCol   `json:"dropped_columns" yaml:"dropped_columns"`
			IssueCountersMigrated  int            `json:"issue_counters_migrated" yaml:"issue_counters_migrated"`
			// #2009: does the decrypted payload match what the manifest
			// recorded, and did the insert land what the payload carries.
			PayloadRowCountMismatches []rowCountMismatch `json:"payload_row_count_mismatches" yaml:"payload_row_count_mismatches"`
			RowsInsertedShortfalls    []rowCountMismatch `json:"rows_inserted_shortfalls" yaml:"rows_inserted_shortfalls"`
			// #2226: a forked restore regenerates the ids the journal
			// hash chain commits to, so the chain is re-signed at a new
			// genesis. Zero on a plain restore.
			JournalEntriesResigned     int `json:"journal_entries_resigned" yaml:"journal_entries_resigned"`
			JournalCheckpointsResigned int `json:"journal_checkpoints_resigned" yaml:"journal_checkpoints_resigned"`
			// #2274: capability token rows the fork re-keyed, per table.
			// nil on a plain restore, which re-keys nothing.
			CapabilityTokensReminted map[string]int `json:"capability_tokens_reminted" yaml:"capability_tokens_reminted"`
			// Attachment files written, already there, absent from the
			// bundle (their downloads will 404) and left alone because a
			// different file sat at the path.
			AttachmentsRestored       int `json:"attachments_restored" yaml:"attachments_restored"`
			AttachmentsAlreadyPresent int `json:"attachments_already_present" yaml:"attachments_already_present"`
			AttachmentsMissing        int `json:"attachments_missing" yaml:"attachments_missing"`
			AttachmentsConflicts      int `json:"attachments_conflicts" yaml:"attachments_conflicts"`
			// Every gap the restore could not close, and each crew's
			// environment outcome.
			Incomplete   []backup.IncompleteItem     `json:"incomplete" yaml:"incomplete"`
			Environments []backup.EnvironmentOutcome `json:"environments" yaml:"environments"`
			// Users created here and the instance roles their bundle rows
			// carried but did not get; rows kept out because the target had
			// revoked them; crews that rebuild their environment; file
			// migrations re-applied to the restored rows.
			UsersCreated         int            `json:"users_created" yaml:"users_created"`
			InstanceRolesDropped int            `json:"instance_roles_dropped" yaml:"instance_roles_dropped"`
			RevokedRowsKept      map[string]int `json:"revoked_rows_kept" yaml:"revoked_rows_kept"`
			RightsNotRestored    map[string]int `json:"rights_not_restored" yaml:"rights_not_restored"`
			InvitationsWaiting   int            `json:"invitations_waiting" yaml:"invitations_waiting"`
			SwitchedOff          int            `json:"switched_off" yaml:"switched_off"`
			WorkEnded            int            `json:"work_ended" yaml:"work_ended"`
			// Artifacts that stay whole, new names, and what did not come back
			// as it was.
			ArtifactsKept       int                    `json:"artifacts_kept" yaml:"artifacts_kept"`
			ArtifactsRenamed    []string               `json:"artifacts_renamed" yaml:"artifacts_renamed"`
			Changes             []backup.RestoreChange `json:"changes" yaml:"changes"`
			EnvironmentRebuilds []string               `json:"environment_rebuilds" yaml:"environment_rebuilds"`
			MigrationReplays    []int                  `json:"migration_replays" yaml:"migration_replays"`
			// Short addresses of artifacts that stayed where they are.
			AddressesKeptOut []string `json:"addresses_kept_out" yaml:"addresses_kept_out"`
			// Whom the restore takes for an account here (dry run).
			PeopleToConfirm []backup.PersonMatch `json:"people_to_confirm" yaml:"people_to_confirm"`
			ConfirmPeople   string               `json:"confirm_people" yaml:"confirm_people"`
			// What was missing and what is here and stays.
			CrewFiles []backup.CrewFiles `json:"crew_files" yaml:"crew_files"`
			RowsHere  map[string]int     `json:"rows_here" yaml:"rows_here"`
			// ok | partial | failed, as the server classified it, and the
			// restore_reports row it was recorded as. Empty from a server
			// older than the classification.
			Result   string `json:"result" yaml:"result"`
			ReportID string `json:"report_id" yaml:"report_id"`
		}
		doc, err := readJSONDocument(resp, &out)
		if err != nil {
			return err
		}
		// --format json/yaml/ndjson: the server's whole response on stdout,
		// and the same exit code the human form gets.
		if f := resolvedFormatter(cmd); !f.RoutesToHuman() {
			if err := f.Machine(doc); err != nil {
				return err
			}
			return restoreOutcomeError(out.Result, out.ReportID, backup.IncompleteCount(out.Incomplete), dryRun)
		}
		prefix := "Restore complete"
		if out.Result == backup.RestoreResultPartial {
			prefix = "Restore finished with gaps"
		}
		if dryRun {
			// The admin asked for a verify-only run. No workspace /
			// crew / agent rows changed and the docker phase was
			// skipped; the only side effect is one
			// backup.restore.dry_run row in the audit log so an
			// auditor can see who tested what.
			prefix = "Restore validation complete (dry-run; no workspace/crew data changes applied)"
		}
		msg := fmt.Sprintf(
			"%s — workspace=%s crews=%d rows=%d",
			prefix, out.RestoredWs, out.CrewsCount, out.RowsInserted,
		)
		if out.RestoredWorkspaceID != "" {
			msg += " id=" + out.RestoredWorkspaceID
		}
		cli.PrintSuccess(msg)
		printWhatStays(out.CrewFiles, out.RowsHere, out.DroppedCrewFilesystems, out.DockerPhaseSkipped, dryRun)
		printRestoreChanges(out.ArtifactsKept, out.ArtifactsRenamed, out.Changes, dryRun)
		if len(out.PeopleToConfirm) > 0 {
			fmt.Println("Check each of these people outside this backup:")
			for _, person := range out.PeopleToConfirm {
				fmt.Println("  " + person.String())
			}
			fmt.Println("To confirm exactly these, restore with --confirm-people " + out.ConfirmPeople)
		}
		// The docker-phase warning only matters on a real restore —
		// dry-run never touches docker, so surfacing "you still need
		// to provision crews" would mislead the admin into thinking
		// the DB mutated when it did not.
		//
		// The old text told the admin to "re-run restore without the
		// rewrite flag", which the server rejects 100% of the time — the
		// forked workspace can never match the bundle's id or slug
		// (#1716). What lands the files is --files-only, authorised by
		// the provenance this very restore just recorded. Naming the
		// crews matters too: the server has always known which ones lost
		// their filesystem data and never told anyone.
		if !dryRun && out.DockerPhaseSkipped {
			target := out.RestoredWorkspaceID
			if target == "" {
				target = "<workspace>"
			}
			warning := "Docker phase skipped (--as-workspace/--as-crew supplied) — crew files are NOT restored yet."
			if len(out.DroppedCrewFilesystems) > 0 {
				warning += fmt.Sprintf("\n  Crews still missing their container state: %s.", strings.Join(out.DroppedCrewFilesystems, ", "))
			}
			// Command names come from internal/backup so this copy — the
			// one the operator actually reads — cannot drift from the
			// server's. It said `crew provision` for a while after the
			// server stopped: provision builds an image, and --files-only
			// writes by exec'ing into a container that has to be running.
			steps := backup.ForkedRestoreSteps("<crew>", target, args[0])
			warning += fmt.Sprintf("\n  Finish the restore with:\n    %s\n    %s", steps[0], steps[1])
			cli.PrintWarning(warning)
		}
		// A re-signed chain is not a warning — the restore did the right
		// thing — but it IS a change of meaning the operator has to be
		// handed at the moment it happens: the fork's journal verifies
		// clean while attesting to THIS instance only, with no
		// cryptographic link back to the source's history. Saying nothing
		// would let a later clean `journal verify` be read as provenance
		// the fork does not have.
		//
		// Printed on a dry run too, and unlike the docker warning it
		// belongs there: "this fork would start a new chain" is exactly
		// what an operator wants to hear BEFORE cutover, not after.
		if out.JournalEntriesResigned > 0 {
			verb, tense := "re-signed", "starts"
			if dryRun {
				verb, tense = "would be re-signed", "would start"
			}
			note := fmt.Sprintf("Journal chain %s: %d entries", verb, out.JournalEntriesResigned)
			if out.JournalCheckpointsResigned > 0 {
				note += fmt.Sprintf(", %d compaction checkpoints", out.JournalCheckpointsResigned)
			}
			note += fmt.Sprintf(".\n  The fork %s a NEW chain under this instance's key — it no longer links back to the source workspace.", tense)
			note += "\n  Recorded in the fork's own journal as a `backup.chain_resigned` entry."
			cli.PrintSuccess(note)
		}
		// #2274: a fork does not inherit live capabilities. Every
		// invitation link, /exposed/ URL, webhook and public-page token
		// keeps working ONLY against the source; the fork's copies
		// arrived with fresh secrets the operator has to re-issue.
		// Printed on a dry run too, for the same reason the journal
		// note is: "your integrations will arrive revoked" is a
		// pre-cutover fact.
		if len(out.CapabilityTokensReminted) > 0 {
			tables := make([]string, 0, len(out.CapabilityTokensReminted))
			n := 0
			for table, count := range out.CapabilityTokensReminted {
				tables = append(tables, fmt.Sprintf("%s (%d)", table, count))
				n += count
			}
			sort.Strings(tables)
			verb := "re-keyed"
			if dryRun {
				verb = "would be re-keyed"
			}
			note := fmt.Sprintf("Capability tokens %s: %d row(s) across %s.\n"+
				"  The source's invitation links, exposed URLs, webhooks and public links keep working ONLY against the source.\n"+
				"  Re-send the fork's invitations from its member list; re-create or rotate its webhooks, exposures and public links.",
				verb, n, strings.Join(tables, ", "))
			cli.PrintWarning(note)
		}
		// CrewsRestored, not CrewsCount: the first is what landed, the
		// second is what the bundle describes. Printing the bundle's
		// number here would report a resume that wrote to nothing as a
		// success — the same shape of claim the manifest used to make
		// about memory it did not contain.
		if !dryRun && filesOnly {
			cli.PrintSuccess(fmt.Sprintf("Container state landed for %d of %d crew(s) in the bundle; no database rows were changed.",
				out.CrewsRestored, out.CrewsCount))
		}
		// Unlike the docker warning this one DOES matter on a dry run:
		// "this bundle carries credentials at a tier that does not
		// exist" is exactly what an admin wants to hear before they
		// commit to the restore, not after.
		if out.SecurityLevelClamped > 0 {
			verb := "were clamped to"
			if dryRun {
				verb = "would be clamped to"
			}
			details := make([]string, 0, len(out.SecurityLevelClamps))
			for _, c := range out.SecurityLevelClamps {
				label := c.CredentialID
				if c.Name != "" {
					label = c.Name
				}
				details = append(details, fmt.Sprintf("%s (bundle said %s)", label, c.From))
			}
			more := ""
			if out.SecurityLevelClamped > len(details) {
				more = fmt.Sprintf(" (+%d more)", out.SecurityLevelClamped-len(details))
			}
			cli.PrintWarning(fmt.Sprintf(
				"%d credential(s) carried a security_level outside L1-L4 and %s the strictest tier: %s%s. Re-set each one with `crewship credential update <name> --security-level N`.",
				out.SecurityLevelClamped, verb, strings.Join(details, ", "), more))
		}
		// Also a dry-run-relevant warning, and for a stronger reason than
		// the clamp: a clamped credential is still restored, whereas a row
		// that needed a dropped column to satisfy a NOT NULL or a primary
		// key was not restored at all and nothing else in this output says
		// so. `rows=` counts what landed, not what was meant to (#2034).
		if out.ColumnsDropped > 0 {
			verb := "were dropped"
			consequence := "Rows that needed one of those columns to satisfy a NOT NULL or a primary key did NOT land, and the restore could not report them individually."
			if dryRun {
				verb = "would be dropped"
				consequence = "Rows that need one of those columns to satisfy a NOT NULL or a primary key would not be restored. The preview cannot identify individual rows."
			}
			details := make([]string, 0, len(out.DroppedColumns))
			counted := 0
			for _, d := range out.DroppedColumns {
				counted += d.Rows
				details = append(details, fmt.Sprintf("%s.%s (%d row(s))", d.Table, d.Column, d.Rows))
			}
			more := ""
			if out.ColumnsDropped > counted {
				more = fmt.Sprintf(" (+%d more)", out.ColumnsDropped-counted)
			}
			cli.PrintWarning(fmt.Sprintf(
				"%d value(s) in this bundle %s because this instance's schema has no such column: %s%s.\n"+
					"  The bundle was written against a different schema. %s\n"+
					"  Check the tables named above before treating this restore as complete.",
				out.ColumnsDropped, verb, strings.Join(details, ", "), more, consequence))
		}
		// Informational, not a warning: a migrated counter is the restore
		// doing exactly what it should with a pre-#1797 bundle (#2034).
		// Surfaced because "your counter came from a different key than the
		// one on disk" is worth an admin seeing once.
		if out.IssueCountersMigrated > 0 {
			verb := "migrated"
			if dryRun {
				verb = "would be migrated"
			}
			cli.PrintSuccess(fmt.Sprintf(
				"%d issue_counters row(s) from a pre-#1797 bundle %s from crew_id to (workspace_id, prefix).",
				out.IssueCountersMigrated, verb))
		}
		// #2009: does the decrypted payload actually carry what the
		// manifest claimed at create time. Distinct from columns_dropped —
		// this is the bundle disagreeing with its OWN manifest, not with
		// the target schema.
		if len(out.PayloadRowCountMismatches) > 0 {
			details := make([]string, 0, len(out.PayloadRowCountMismatches))
			for _, m := range out.PayloadRowCountMismatches {
				details = append(details, fmt.Sprintf("%s (recorded %d, actual %d)", m.Table, m.Recorded, m.Actual))
			}
			cli.PrintWarning(fmt.Sprintf(
				"This bundle's payload does not match its own manifest for %d table(s): %s.\n"+
					"  The manifest was written against a different dump than the payload carries — treat this bundle as suspect before relying on it for disaster recovery.",
				len(out.PayloadRowCountMismatches), strings.Join(details, "; ")))
		}
		// #2009: did the insert pass actually land what the payload
		// carries, table by table — the summary that catches a shortfall
		// none of the more specific reports above (columns_dropped, a PK
		// collision) named. Never printed on a dry run — nothing was
		// inserted to compare.
		//
		// A table can land FEWER rows than recorded (a collision, a
		// dropped column) or MORE (a --as-workspace/--as-crew restore adds
		// a row of its own — a re-signed journal chain entry, a
		// restoring-admin membership row — that the bundle never carried).
		// Split by direction so neither case is reported with the other's
		// wording: "fewer" text pointing at a "more" row would send the
		// operator after a collision that never happened.
		if len(out.RowsInsertedShortfalls) > 0 {
			var fewer, more []string
			for _, m := range out.RowsInsertedShortfalls {
				detail := fmt.Sprintf("%s (recorded %d, landed %d)", m.Table, m.Recorded, m.Actual)
				if m.Actual < m.Recorded {
					fewer = append(fewer, detail)
				} else {
					more = append(more, detail)
				}
			}
			if len(fewer) > 0 {
				cli.PrintWarning(fmt.Sprintf(
					"Fewer rows landed than the manifest recorded for %d table(s): %s.\n"+
						"  Check ColumnsDropped and the tables above for a specific cause; if none apply, a primary-key collision on the target likely swallowed them.",
					len(fewer), strings.Join(fewer, "; ")))
			}
			if len(more) > 0 {
				cli.PrintWarning(fmt.Sprintf(
					"More rows landed than the manifest recorded for %d table(s): %s.\n"+
						"  Expected on a --as-workspace/--as-crew restore, which adds rows of its own (a re-signed journal chain entry, a restoring-admin membership row) that the original bundle did not carry — not a sign of a problem.",
					len(more), strings.Join(more, "; ")))
			}
		}
		printRestoreGaps(out.AttachmentsRestored, out.AttachmentsAlreadyPresent, out.AttachmentsMissing, out.AttachmentsConflicts,
			out.Incomplete, out.Environments, dryRun)
		printRestoreIdentityAndRepairs(restoreRepairs{
			UsersCreated:         out.UsersCreated,
			InstanceRolesDropped: out.InstanceRolesDropped,
			RevokedRowsKept:      out.RevokedRowsKept,
			RightsNotRestored:    out.RightsNotRestored,
			InvitationsWaiting:   out.InvitationsWaiting,
			SwitchedOff:          out.SwitchedOff,
			WorkEnded:            out.WorkEnded,
			EnvironmentRebuilds:  out.EnvironmentRebuilds,
			MigrationReplays:     out.MigrationReplays,
			AddressesKeptOut:     out.AddressesKeptOut,
		}, dryRun)
		if out.Result != "" {
			line := "Result: " + out.Result
			if out.ReportID != "" {
				line += " (report " + out.ReportID + ")"
			}
			if out.Result == backup.RestoreResultOK {
				cli.PrintSuccess(line)
			} else {
				cli.PrintWarning(line)
			}
		}
		return restoreOutcomeError(out.Result, out.ReportID, backup.IncompleteCount(out.Incomplete), dryRun)
	},
}

// printWhatStays says which crew files a restore adds and what it leaves as it
// is today.
func printWhatStays(files []backup.CrewFiles, rows map[string]int, later []string, dockerSkipped, dryRun bool) {
	if len(files) > 0 {
		fmt.Println(map[bool]string{false: "Files added:", true: "Files that would be added:"}[dryRun])
		for _, f := range files {
			fmt.Println("  " + f.String())
		}
	}
	if len(rows) > 0 {
		n := 0
		for _, count := range rows {
			n += count
		}
		fmt.Printf("%d rows of the backup are here already and stay as they are today.\n", n)
	}
	if dryRun {
		fmt.Println("A dry run leaves workspace data and crew files unchanged. The restore checks again before applying changes.")
		if len(later) > 0 && !dockerSkipped {
			cli.PrintWarning("These crews are missing, so their files would need a separate restore after the crews start: " + strings.Join(later, ", "))
		}
		return
	}
	if len(later) > 0 && !dockerSkipped {
		cli.PrintWarning("These crews are not here now, so their files are not added yet: " + strings.Join(later, ", ") +
			". Start each with `crewship crew start <crew>`, then restore again with --files-only.")
	}
}

// printRestoreChanges says what stays whole and what of the backup does not come
// back as it was, with the place to turn it on again.
func printRestoreChanges(kept int, renamed []string, changes []backup.RestoreChange, dryRun bool) {
	if kept > 0 {
		fmt.Printf("%d artifact(s) of the backup are here already and stay as they are. Nothing from the backup %s added to them.\n", kept, map[bool]string{false: "was", true: "would be"}[dryRun])
	}
	if len(renamed) > 0 {
		fmt.Printf("Another artifact has the name now, so these %s back under a new one: %s.\n", map[bool]string{false: "came", true: "would come"}[dryRun], strings.Join(renamed, ", "))
	}
	if len(changes) == 0 {
		return
	}
	fmt.Println(map[bool]string{false: "What did not come back as it was:", true: "What would not come back as it was:"}[dryRun])
	states := map[string]string{backup.RestoredNot: "not restored", backup.RestoredOff: "off", backup.RestoredRestricted: "restricted"}
	for _, change := range changes {
		line := fmt.Sprintf("  %s: %d %s", change.What, change.Count, states[change.State])
		if len(change.Names) > 0 {
			line += " (" + strings.Join(change.Names, ", ")
			if change.Count > len(change.Names) {
				line += ", …"
			}
			line += ")"
		}
		if dryRun && change.Next != "" {
			change.Next = "After a restore: " + change.Next
		}
		fmt.Println(line + ". " + change.Next)
	}
}

// printRestoreGaps prints what the server reported a restore could not bring
// back: attachment files, the incomplete list and each crew's environment.
// These used to be dropped by the CLI, so a partial restore read as complete.
func printRestoreGaps(restored, present, missing, conflicts int, incomplete []backup.IncompleteItem,
	envs []backup.EnvironmentOutcome, dryRun bool) {
	if restored > 0 || present > 0 {
		verb := "restored"
		if dryRun {
			verb = "would be restored"
		}
		cli.PrintSuccess(fmt.Sprintf("Attachment files: %d %s, %d already present.", restored, verb, present))
	}
	if missing > 0 {
		cli.PrintWarning(fmt.Sprintf("%d attachment file(s) are not in this bundle: their chat attachments will not download.", missing))
	}
	if dryRun && conflicts > 0 {
		cli.PrintWarning(fmt.Sprintf("%d attachment file(s) would be left alone because a different file already sits at the same path.", conflicts))
	} else if conflicts > 0 {
		cli.PrintWarning(fmt.Sprintf("%d attachment file(s) were left alone because a different file already sits at the same path.", conflicts))
	}
	if len(incomplete) > 0 {
		lines := make([]string, 0, len(incomplete))
		for _, it := range incomplete {
			l := fmt.Sprintf("  %s ×%d — %s", it.Kind, it.Count, it.Detail)
			if it.Workspace != "" {
				l += " (workspace " + it.Workspace + ")"
			}
			lines = append(lines, l)
		}
		label := "Not restored"
		if dryRun {
			label = "Would not be restored"
		}
		cli.PrintWarning(fmt.Sprintf("%s (%d gap(s)):\n%s", label, backup.IncompleteCount(incomplete), strings.Join(lines, "\n")))
	}
	for _, e := range envs {
		line := fmt.Sprintf("Environment %s: %s", e.Crew, e.Result)
		if e.Reason != "" {
			line += " — " + e.Reason
		}
		for _, u := range e.Unsafe {
			line += "\n  not carried over for safety: " + u
		}
		if e.Result == backup.EnvRestored {
			cli.PrintSuccess(line)
		} else {
			cli.PrintWarning(line)
		}
	}
}

// restoreRepairs is what a restore changed on its way in that the operator
// has to be told: identities it created, authority it did not grant, rows it
// kept revoked, environments it rebuilds and migrations it re-applied.
type restoreRepairs struct {
	SwitchedOff          int
	WorkEnded            int
	UsersCreated         int
	InstanceRolesDropped int
	RevokedRowsKept      map[string]int
	RightsNotRestored    map[string]int
	InvitationsWaiting   int
	EnvironmentRebuilds  []string
	MigrationReplays     []int
	AddressesKeptOut     []string
}

// printRestoreIdentityAndRepairs prints restoreRepairs in the human form.
// Created users are a warning: somebody has to check each of them before they
// can sign in.
func printRestoreIdentityAndRepairs(r restoreRepairs, dryRun bool) {
	if dryRun && r.UsersCreated > 0 {
		cli.PrintWarning(fmt.Sprintf("%d person(s) would be added suspended and without a password. No instance roles would be granted.", r.UsersCreated))
	} else if r.UsersCreated > 0 {
		msg := fmt.Sprintf("%d person(s) from the bundle had no account here. They were added suspended and without a password, so that their work keeps its author. An instance administrator checks each of them before letting them in.", r.UsersCreated)
		if r.InstanceRolesDropped > 0 {
			msg += fmt.Sprintf("\n  %d of them carried an instance role in the bundle; a workspace or crew bundle never grants instance authority, so they were created without it.", r.InstanceRolesDropped)
		}
		cli.PrintWarning(msg)
	}
	// The preview counts memberships but does not calculate pending invitations.
	if n := r.RightsNotRestored["workspace_members"]; dryRun && n > 0 {
		cli.PrintWarning(fmt.Sprintf("%d workspace membership(s) would be left out. Existing members would keep their current roles.", n))
	} else if !dryRun && (n > 0 || r.InvitationsWaiting > 0) {
		cli.PrintWarning(fmt.Sprintf("Memberships, roles and grants are not taken from a backup: who is a member here keeps today's role. %d of the bundle's %d member(s) wait for an instance administrator to approve their invitation (crewship admin instance invitations).", r.InvitationsWaiting, n))
	}
	if dryRun && r.SwitchedOff > 0 {
		cli.PrintWarning(fmt.Sprintf("%d schedule(s), webhook(s) and automation(s) would be switched off.", r.SwitchedOff))
	} else if r.SwitchedOff > 0 {
		cli.PrintWarning(fmt.Sprintf("%d schedule(s), webhook(s) and automation(s) came back switched off. Turn on those that should run.", r.SwitchedOff))
	}
	if dryRun && r.WorkEnded > 0 {
		cli.PrintWarning(fmt.Sprintf("%d run(s), mission(s) and queued task(s) would not resume after a restore.", r.WorkEnded))
	} else if r.WorkEnded > 0 {
		cli.PrintWarning(fmt.Sprintf("%d run(s), mission(s) and queued task(s) were under way when the backup was made. They were not continued. Start again those that are still needed.", r.WorkEnded))
	}
	if len(r.RevokedRowsKept) > 0 {
		tables := make([]string, 0, len(r.RevokedRowsKept))
		n := 0
		for table, count := range r.RevokedRowsKept {
			tables = append(tables, fmt.Sprintf("%s (%d)", table, count))
			n += count
		}
		sort.Strings(tables)
		if dryRun {
			cli.PrintSuccess(fmt.Sprintf("%d bundle row(s) would remain revoked across %s.", n, strings.Join(tables, ", ")))
		} else {
			cli.PrintSuccess(fmt.Sprintf("Kept revoked: %d bundle row(s) across %s were not restored because they were revoked on this instance after the bundle was taken.",
				n, strings.Join(tables, ", ")))
		}
	}
	if len(r.EnvironmentRebuilds) > 0 {
		verb := "rebuild"
		if dryRun {
			verb = "would rebuild"
		}
		cli.PrintWarning(fmt.Sprintf("Crews that %s their environment on next start (the recorded image is neither in the bundle nor on this instance, so newer dependencies may be installed): %s.",
			verb, strings.Join(r.EnvironmentRebuilds, ", ")))
	}
	if len(r.MigrationReplays) > 0 {
		verb := "were re-applied"
		if dryRun {
			verb = "would be re-applied"
		}
		cli.PrintSuccess(fmt.Sprintf("The bundle predates %d database migration(s) this instance has run; they %s to the restored rows: %s.",
			len(r.MigrationReplays), verb, joinInts(r.MigrationReplays)))
	}
	if len(r.AddressesKeptOut) > 0 {
		verb := "were not restored"
		if dryRun {
			verb = "would not be restored"
		}
		cli.PrintWarning(fmt.Sprintf("%d short address(es) of artifacts %s, because an address belongs to one workspace of an instance: %s. Choose new ones where they are needed.",
			len(r.AddressesKeptOut), verb, strings.Join(r.AddressesKeptOut, ", ")))
	}
}

// restoreOutcomeError turns the server's restore classification into the
// command's exit: nil for ok (or a server too old to classify), a
// partialResultError (exit 10) for partial, and a plain error (exit 1) for
// failed. A dry run is judged the same way: it reports what the real restore
// would do, and a pre-restore gate must not pass a restore that would come
// back partial.
func restoreOutcomeError(result, reportID string, gaps int, dryRun bool) error {
	what := "the restore"
	if dryRun {
		what = "the restore (dry run)"
	}
	ref := ""
	if reportID != "" {
		ref = "; report " + reportID
	}
	switch result {
	case backup.RestoreResultPartial:
		if dryRun {
			return newPartialResultError("the restore would be partial (%d listed gap(s); see the warnings or the response fields%s)", gaps, ref)
		}
		return newPartialResultError("%s finished as partial: not everything in the bundle came back (%d listed gap(s); see the warnings or the response fields%s)", what, gaps, ref)
	case backup.RestoreResultFailed:
		return fmt.Errorf("%s failed%s", what, ref)
	}
	return nil
}

var backupDeleteCmd = &cobra.Command{
	Use:   "delete <file>",
	Short: "Delete a backup bundle from disk",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := requireAuth(); err != nil {
			return err
		}
		if err := requireWorkspace(); err != nil {
			return err
		}
		force := skipConfirm(cmd)
		// Interactive confirmation unless --yes/--force. Silent deletion
		// of a multi-GB bundle from a fat-fingered command is exactly the
		// kind of footgun we want to put behind a speed bump. When
		// stdin isn't a TTY (scripts, CI) we require pre-confirmation
		// instead of prompting.
		if !force {
			if !term.IsTerminal(int(os.Stdin.Fd())) {
				return fmt.Errorf("refusing to delete %s without --yes (or --force) in a non-interactive session", args[0])
			}
			fmt.Fprintf(os.Stderr, "Delete backup %s? [y/N] ", args[0])
			reader := bufio.NewReader(os.Stdin)
			line, _ := reader.ReadString('\n')
			line = strings.TrimSpace(strings.ToLower(line))
			if line != "y" && line != "yes" {
				fmt.Fprintln(os.Stderr, "Aborted.")
				return nil
			}
		}
		client := newAPIClient()
		resp, err := client.Delete(backupRoute("/api/v1/admin/backups?path=" + encodeQuery(args[0])))
		if err != nil {
			return err
		}
		if err := cli.CheckError(resp); err != nil {
			return err
		}
		resp.Body.Close()
		cli.PrintSuccess("Backup deleted: " + args[0])
		return nil
	},
}

// readRestoreIdentity reads the age identity `backup restore --identity`
// sends to the server. The file is parsed with the same reader the offline
// commands use (recover, drill), and must hold exactly one native age
// identity (X25519 or post-quantum hybrid):
// the API takes one key, and silently picking one of several would decrypt
// with a key the operator did not choose. Empty file name → no identity.
func readRestoreIdentity(file, passphraseFile string, useKeyring bool) (string, error) {
	if file == "" {
		return "", nil
	}
	if passphraseFile != "" || useKeyring {
		return "", errors.New("supply only one of --identity or --passphrase-file / --use-keyring")
	}
	ids, err := convert.ParseIdentityFile(file)
	if err != nil {
		return "", fmt.Errorf("--identity: %w", err)
	}
	if len(ids) != 1 {
		return "", fmt.Errorf("--identity: %s holds %d identities; the server takes exactly one", file, len(ids))
	}
	key, ok := backup.IdentityString(ids[0])
	if !ok {
		return "", fmt.Errorf("--identity: %s does not hold an age secret key (AGE-SECRET-KEY-1… or AGE-SECRET-KEY-PQ-1…)", file)
	}
	return key, nil
}
