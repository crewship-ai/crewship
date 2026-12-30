//go:build !clionly

package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/writerlease"
	"github.com/spf13/cobra"
	sqlite "modernc.org/sqlite"
)

var (
	restoreSnapshotList  bool
	restoreSnapshotYes   bool
	restoreSnapshotForce bool
)

// dbConfirm is confirmInteractive, indirected so the tests can occupy the
// window the prompt opens. That window is the whole point of the re-probe
// below: the prompt blocks for as long as the operator takes to read it, and
// what a test needs to do is take the database *during* it. Nothing in
// production reassigns this.
var dbConfirm = confirmInteractive

// dbWriteGuard answers "may this command rewrite the database at path right
// now?" for the two commands that do it in place.
//
// Three outcomes, deliberately not collapsed into two:
//
//   - free — proceed.
//   - definitely in use — hard refusal, which --force does NOT lift. A live
//     crewshipd holding the file is a knowable fact, and writing under it is
//     the torn-database outcome the guard exists for.
//   - indeterminate, i.e. the probe itself failed (corrupt header, unreadable
//     file) — refusal by default, liftable with --force. Refusing outright
//     locked the operator out of the recovery path: a corrupt database cannot
//     answer the probe, and a corrupt database is exactly what
//     restore-snapshot is for. With "everything goes through the CLI, never a
//     DB shell" there was then nothing legitimate left to do. Fail-open
//     ("could not probe, assume free") is not the alternative — that is the
//     original defect this guard replaced — so the override is explicit,
//     per-invocation and loud.
type dbWriteGuard struct {
	path  string // the database file about to be rewritten
	verb  string // present participle for the refusals: "restoring", "repairing"
	risk  string // what a live server suffers if we write anyway
	force bool
}

// check probes the database and reports why the command must not continue.
//
// announce covers the --force warning only. The guard runs twice per command —
// once before the confirmation prompt, once immediately before the write — and
// printing the same paragraph twice would read like two separate problems.
func (g dbWriteGuard) check(announce bool) error {
	inUse, err := databaseInUse(g.path)
	switch {
	case err != nil && !g.force:
		// Fail closed, but honestly: "we could not open the file" is not "a
		// server is running", and sending the operator to hunt for a process
		// that does not exist is how the old message wasted time. Name the
		// probe's own error, and name the one flag that gets past it.
		return fmt.Errorf("cannot determine whether %s is in use, so not %s: %w — "+
			"a corrupt or unreadable database cannot answer this probe, which is exactly the state this command exists for; "+
			"if you have checked that no crewshipd is running, re-run with --force",
			g.path, g.verb, err)

	case err != nil:
		// --force, and the probe could not answer. Proceed, but leave a
		// record: an override nobody can see in the transcript afterwards is
		// indistinguishable from the silent fail-open this guard replaced.
		if announce {
			fmt.Fprintf(os.Stderr,
				"WARNING: --force: could not determine whether %s is in use: %v\n"+
					"WARNING: %s it anyway, on your word that no crewshipd holds it open.\n"+
					"WARNING: If one does, %s.\n",
				g.path, err, g.verb, g.risk)
		}
		return nil

	case inUse:
		// Not overridable. --force exists for the question the probe could not
		// answer; this one it answered, and the answer is the failure mode the
		// guard was written for.
		return fmt.Errorf("%s is open by another process (most likely a running crewshipd) — stop it before %s; %s "+
			"(--force does not override this: it lifts an indeterminate probe, not a database that is definitely in use)",
			g.path, g.verb, g.risk)
	}
	return nil
}

// warnDBLocalOnly is gone, and so is the isLoopbackServerURL exemption that
// made it quiet. It printed a note only when the CLI's server was a REMOTE
// host, on the reasoning that a server on localhost must be using the local
// data directory. That inference is false wherever crewshipd runs with its own
// DATABASE_URL — every dev clone (file:./crewship.db), every container, every
// multi-instance box — and it is why a whole family of commands answered from
// the wrong database for months (#2086). Its replacement is requireLocalDB in
// local_db_target.go, which names the file every time and refuses, loopback or
// not, when the operator has named a server without saying --local.

var dbCmd = &cobra.Command{
	Use:   "db",
	Short: "Maintenance on the database FILE on this host (snapshots, restore, ledger)",
	Long: `Host-side maintenance for the Crewship SQLite file on this machine —
DATABASE_URL when set, otherwise the data directory.

Nothing here goes over HTTP, so nothing here can act on a remote
instance. Because of that, these commands refuse to run when
--server / CREWSHIP_SERVER / --profile names a server, unless you
pass --local to say you mean the file on this host. A server on
localhost is not an exemption: it may well be running against a
different database than the one in your data directory.`,
}

var restoreSnapshotCmd = &cobra.Command{
	Use:   "restore-snapshot [snapshot]",
	Short: "Restore the database from a pre-migration snapshot",
	Long: `Restore the local database from a pre-migration snapshot.

Crewship writes a snapshot ("<db>.pre-migrate-*.bak") automatically before
applying pending migrations. Restoring one is the database half of a
downgrade: pair it with reinstalling the older binary (see the upgrades
guide). Forward-only migrations mean a newer schema won't boot under an older
binary until the snapshot is restored.

  crewship db restore-snapshot --list        # show available snapshots
  crewship db restore-snapshot               # restore the one from before the last upgrade
  crewship db restore-snapshot <file>.bak    # restore a specific snapshot

Without a name the command takes the snapshot from before the last upgrade, and
only when it can prove that. An upgrade that was interrupted and started again
keeps that one. Otherwise the command stops and lists the snapshots. One that
an older version left without a record needs its name and "--unknown-origin". An
incomplete copy is never restored.

Stop crewshipd before restoring — a running server holds the database open.
The current database is copied aside to "<db>.before-restore-<ts>-<unique>" first.
No command puts it back, and a later upgrade does not merge it.

The command first compares who and what can get in: accounts with their
passwords, roles and suspensions, workspace and crew members, direct, file,
page and folder grants, invitations, account and client links, webhooks,
public links, open ports, standing approvals, stored secrets, integrations,
the limits of crews and agents, routines and automations. Set
CREWSHIP_OWNER_EMAIL to the value the server has, or to an empty one, because it
decides who administers the instance. When the snapshot would bring back anything that was removed or changed since, or the two databases cannot be
compared, it stops before it changes anything and lists what would return.
Neither "--yes" nor "--force" overrides that. Access that exists only in the
current database is listed and goes away with the restore.

The older server deletes attachments, files of routines and pages and memory
versions that its database does not name. Before the restore the command copies
those files to "<db>.files-before-restore-<id>". It reads their paths from the
configuration of the server: pass the same "--config" and "--data-dir" as to
"crewship start". It stops when they are not there or do not fit on the disk.

It also deletes the home and tools volumes of crews that its database does not
have or has as deleted. The command asks Docker or Podman for them and stops
until a container outside of Crewship keeps each one. It prints the commands.
An engine that does not answer stops the restore too.

A version from before each workspace had only its own Composio key uses a key of
the server for all of them. Going back to one, the command has to read the
configuration of the server and find no such key there, and it needs
"--composio-key-revoked".

Browser sign-ins stored in the snapshot are removed, so everybody signs in
again.

A CLI token keeps working only when it is active and unchanged both in the
snapshot and in the current database. Every other token in the snapshot is
revoked. When the tokens of either database cannot be read for certain, all of
them are, and the command says so.

Before overwriting, and again immediately before the swap, the command checks
whether anything still has the database open, by locking the file itself. If
the file is too damaged to answer that check — which is one of the reasons you
would be restoring a snapshot in the first place — it stops and tells you what
the check hit. "--force" continues past THAT, and only that: it is your
statement that no crewshipd is running. It does not override a database that
is definitely in use; that answer is knowable, and restoring under a live
server tears the file. It does not make a damaged database comparable either.`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		// `db` is host-side maintenance on the LOCAL SQLite file, and this one
		// overwrites it. When the CLI is pointed at a server, that is a
		// contradiction the command cannot resolve on the operator's behalf —
		// restoring a snapshot over the wrong database is not undone by a
		// warning. (Contrast: `nuke` acts through the remote API and is the
		// model for remote-destructive commands.)
		putBack, err := useDataDirFlag(cmd)
		if err != nil {
			return err
		}
		defer putBack()
		localDB, err := requireLocalDB(cmd, "crewship db restore-snapshot", "")
		if err != nil {
			return err
		}
		dbPath := localDB.Path

		snaps, err := database.ListSnapshots(dbPath)
		if err != nil {
			return fmt.Errorf("list snapshots: %w", err)
		}

		if restoreSnapshotList {
			if len(snaps) == 0 {
				fmt.Printf("No pre-migration snapshots found next to %s\n", dbPath)
				return nil
			}
			fmt.Printf("Pre-migration snapshots for %s (newest first):\n\n", dbPath)
			for _, s := range snaps {
				fmt.Printf("  %s\n    v%d → v%d   %s   %.1f MB\n",
					s.Name, s.FromVersion, s.ToVersion,
					s.TakenAt.Format(time.RFC3339), float64(s.Size)/(1<<20))
				fmt.Printf("    %s\n", snapshotOrigin(cmdContext(cmd), dbPath, s.Path))
			}
			return nil
		}

		// Refuse if the file we are about to overwrite is open right now. The
		// question that matters is "is anyone using THIS database", and the
		// only thing that can answer it is the database file itself — see
		// databaseInUse for why the old health-endpoint probe could not.
		//
		// A probe failure is not a pass: if we cannot even open the file we
		// have no idea whether a server holds it, and guessing "free" is how
		// you tear a live DB. Fail closed, but say what actually happened
		// instead of claiming a server is running.
		//
		// This first check is here, before the snapshot is chosen and the
		// confirmation asked, so an operator who left crewshipd running is
		// told immediately rather than after answering a question that could
		// never have been honoured. It is NOT the check that makes the swap
		// safe — see the re-probe below.
		guard := dbWriteGuard{
			path:  dbPath,
			verb:  "restoring",
			risk:  "a live server holds the database open and would see a torn file",
			force: restoreSnapshotForce,
		}
		if err := guard.check(true); err != nil {
			return err
		}

		release, err := database.CopyCurrent(dbPath)
		if err != nil {
			return fmt.Errorf("restore stopped, the database was not changed: %w", err)
		}
		defer func() { release() }()

		// Pick the snapshot: explicit arg, else the one from before the last
		// upgrade. The newest one is not it when an upgrade was interrupted.
		var target string
		switch {
		case len(args) == 1:
			target = args[0]
			if filepath.Base(target) == target {
				// Bare name → resolve beside the DB.
				target = filepath.Join(filepath.Dir(dbPath), target)
			}
		case len(snaps) == 0:
			return fmt.Errorf("no pre-migration snapshots found next to %s (nothing to restore)", dbPath)
		default:
			if target, err = database.DefaultSnapshot(cmdContext(cmd), dbPath); err != nil {
				if damage := database.DatabaseDamage(cmdContext(cmd), dbPath); damage != nil {
					return damagedDatabaseStop(dbPath, damage)
				}
				return unreadDatabaseStop(cmdContext(cmd), dbPath, err, snapshotChoiceStop(cmdContext(cmd), dbPath, snaps, err))
			}
		}
		if err := checkSnapshotOrigin(cmd, dbPath, target); err != nil {
			return err
		}

		fmt.Printf("Restore %s\n     ← %s\n", dbPath, target)
		// Before the question: nobody should agree to a restore that then stops.
		// RestoreSnapshotReport compares again, right before the swap.
		// The services of crews can be encrypted with the key of the server. When
		// it is not there, the comparison says so.
		root, err := database.ResolveDataDirRoot("") // where the server keeps its key
		if err == nil {
			err = adoptPersistedMasterKeys(root)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "WARNING: the stored key of the server could not be read: %v\n", err)
		}
		access, err := database.CompareSnapshotAccess(dbPath, target)
		if err != nil || len(access.Returns) > 0 {
			return unreadDatabaseStop(cmdContext(cmd), dbPath, err, snapshotAccessStop(&database.SnapshotAccessError{Returns: access.Returns, Err: err}))
		}
		fmt.Print(sideDamage(access.Damaged))
		if len(access.Lost) > 0 {
			fmt.Println("This access was given after the snapshot was taken and goes away:")
			for _, lost := range access.Lost {
				fmt.Printf("  - %s\n", lost)
			}
		}
		for _, note := range access.Notes {
			fmt.Println(note)
		}
		fmt.Print(keptChatsNotice(access.Chats))
		fmt.Print(endedLinksNotice(access.Ended))
		fmt.Print(suspendedAccountsNotice(access.Suspended))
		fmt.Print(snapshotWorkBefore(access.Work))
		fmt.Print(composioOffNotice(access.Composio))
		if err := checkComposioServerKey(cmd, access.Composio); err != nil {
			return err
		}
		volumes, err := checkCrewVolumes(cmd, dbPath, target)
		if err != nil {
			return unreadDatabaseStop(cmdContext(cmd), dbPath, err, err)
		}
		if accepted, _ := cmd.Flags().GetBool("accept-kept-volumes"); len(volumes) > 0 && restoreSnapshotYes && !accepted {
			return fmt.Errorf("restore stopped, the database was not changed: the older server will not know the crews of these volumes, and only the named containers keep them:\n%sAgree with --accept-kept-volumes; --yes is not enough", volumes)
		}
		options, err := snapshotFileOptions(cmd)
		if err != nil {
			// Only a restore that has files to copy needs the paths.
			fmt.Fprintf(os.Stderr, "WARNING: the paths of the server could not be read: %v\n", err)
		}
		files, err := database.PlanSnapshotFiles(dbPath, target, options)
		if err != nil {
			return unreadDatabaseStop(cmdContext(cmd), dbPath, err, snapshotFilesStop(err))
		}
		fmt.Print(snapshotFilesReport(files, false))
		fmt.Println("What happened after the snapshot is not in the restored history. It stays only in the copy of the current database.")
		fmt.Println("The current database will be copied aside to a .before-restore-* file first.")
		fmt.Println("Sign-ins stored in the snapshot will be removed: everybody signs in again.")
		fmt.Println("CLI tokens that were revoked, changed or have expired since then will not work.")
		fmt.Print(lostWorkNotice(cmd, dbPath, target, access.Damaged, len(files.Missing) > 0))
		if len(volumes) > 0 {
			fmt.Printf("The older server will not know the crews of these volumes. Only the named containers keep them, and that is not a backup:\n%s", volumes)
			if !restoreSnapshotYes && !dbConfirm("Will you leave these containers there until you are back on the newer version?") {
				return fmt.Errorf("aborted (pass --yes --accept-kept-volumes to skip confirmation)")
			}
		}
		if !restoreSnapshotYes && !dbConfirm("Proceed?") {
			return fmt.Errorf("aborted (pass --yes to skip confirmation)")
		}

		// Ask again, immediately before the swap. The prompt above is unbounded
		// — it blocks for as long as the operator takes to read it — and that
		// is ample time for systemd's Restart=always to bring crewshipd back,
		// or for a colleague to start it. RestoreSnapshot then renames a file
		// into place under a process holding the old one open, which is
		// precisely the torn database this guard exists to prevent; the first
		// probe answered about a moment that has already passed. Unlike
		// repair-ledger, whose write is one transaction that SQLite serialises
		// against other connections, a rename has nothing underneath it to
		// catch this, so the re-probe is the backstop for a server that
		// predates the writer lease. A current server holds that lease for
		// its whole life, so taking it here, before the re-probe and across
		// the rename, also closes the gap between the probe and the swap.
		owner, err := writerlease.Acquire(dbPath)
		if err != nil {
			return fmt.Errorf("acquire exclusive restore ownership: %w", err)
		}
		defer owner.Close()
		if err := guard.check(false); err != nil {
			return err
		}
		// A server that ran while the question waited changed the database, and
		// the copy from before the question does not have that.
		release()
		release = func() {}
		again, err := database.CopyCurrent(dbPath)
		if err != nil {
			return fmt.Errorf("restore stopped, the database was not changed: %w", err)
		}
		release = again

		// Copying the files can take long, and somebody can remove a container.
		var volumeStop error
		options.BeforeSwap = func() error {
			current, err := checkCrewVolumes(cmd, dbPath, target)
			volumeStop = err
			if err == nil && !slices.Equal(volumes, current) {
				volumeStop = errors.New("restore stopped, the database was not changed: the crew volume holders changed during the restore. Run the command again to review the current list")
			}
			return volumeStop
		}
		restored, err := database.RestoreSnapshotWithFiles(dbPath, target, options)
		if volumeStop != nil {
			return volumeStop
		}
		var stop *database.SnapshotAccessError
		if errors.As(err, &stop) {
			return unreadDatabaseStop(cmdContext(cmd), dbPath, err, snapshotAccessStop(stop))
		}
		var store *database.SnapshotStoreError
		if errors.As(err, &store) {
			return snapshotFilesStop(err)
		}
		if err != nil {
			// RestoreSnapshot does all fallible prep before the atomic swap,
			// so the live DB file is left in place on error — but a
			// .before-restore-* copy may already have been written, so point
			// there rather than promising nothing changed.
			return unreadDatabaseStop(cmdContext(cmd), dbPath, err, fmt.Errorf("restore failed — database file left in place; a .before-restore-* copy may exist beside it: %w", err))
		}
		if restored.Unsynced != nil {
			fmt.Fprintf(os.Stderr, "WARNING: the snapshot is in place, but its folder could not be written to the disk for certain: %v\nCheck the disk before you start the server. After a power failure the database from before the restore can be there again.\n", restored.Unsynced)
		}
		tokens := restored.Tokens
		fmt.Printf("Restored %s from %s\n", dbPath, filepath.Base(target))
		fmt.Println("Sign-ins stored in the snapshot were removed: everybody signs in again.")
		fmt.Printf("CLI tokens: %d still work, %d revoked.\n", tokens.Kept, tokens.Revoked)
		if tokens.Warning != "" {
			fmt.Fprintf(os.Stderr, "WARNING: %s. Issue new tokens for your automations.\n", tokens.Warning)
		}
		fmt.Print(keptChatsNotice(restored.Chats))
		fmt.Print(endedLinksNotice(restored.Ended))
		fmt.Print(suspendedAccountsNotice(restored.Suspended))
		// The result names only what was switched off. The key matters without it too.
		composio := restored.Composio
		composio.Before = access.Composio.Before
		fmt.Print(composioNextSteps(composio, target))
		fmt.Print(snapshotWorkAfter(restored.Work))
		fmt.Print(snapshotFilesReport(restored.Files, true))
		fmt.Printf("The replaced database, with everything after the snapshot: %s\n", restored.Previous)
		fmt.Print(replacedDatabaseNotice(restored.Previous, len(access.Damaged) > 0))
		fmt.Printf("The record of this restore, with the ID of everything it stopped: %s\n", restored.Record)
		fmt.Println("Keep them, together with the copied files. The restored history does not mention this restore.")
		fmt.Println("Start the matching (older) crewship binary now; it will boot against the restored schema.")
		return nil
	},
}

// snapshotWorkBefore says, before the question, what becomes of unfinished work.
func snapshotWorkBefore(work database.SnapshotWork) string {
	var b strings.Builder
	list := func(title string, lines []string) {
		if len(lines) == 0 {
			return
		}
		fmt.Fprintln(&b, title)
		for _, line := range lines {
			fmt.Fprintf(&b, "  - %s\n", line)
		}
	}
	list("This unfinished work ends for good. Whoever needs it has to start it again:", work.Stopped)
	list("These chat messages will not run by themselves. Their authors have to send them again:", work.Resend)
	list("This waits until an administrator resumes it:", work.Held)
	list("These services of crews stay stopped until somebody starts them:", serviceLines(work.Services))
	list("These backup plans are switched off until somebody switches them on:", work.Backups)
	list("These schedules ran or changed their time after the snapshot. They go on from their next time and do not repeat what ran:", work.Moved)
	list("These schedules are switched off until somebody switches them on:", work.Schedules)
	list("The check before these runs had started, so they are skipped. The run itself may not have happened:", work.Skipped)
	list("The instructions or settings of these agents changed after the snapshot. Their schedules run with those of the snapshot:", work.Agents)
	b.WriteString(retentionLines(work.Retention))
	if len(work.Holds) > 0 {
		fmt.Fprintf(&b, "Automations will start on hold: %s.\n", strings.Join(work.Holds, ", "))
	}
	if work.Repeats() {
		b.WriteString("WARNING: some of this may have finished after the snapshot. Doing it again repeats what it did outside, such as messages, payments or commits.\n")
	}
	return b.String()
}

// retentionLines says how long data is kept after the restore where that
// differs. Going on accepts it, also when it is longer than today.
func retentionLines(windows []database.SnapshotRetention) string {
	if len(windows) == 0 {
		return ""
	}
	var b strings.Builder
	for _, group := range []struct {
		title string
		in    func(database.SnapshotRetention) bool
	}{
		{"This data will be kept FOREVER after the restore, although it is deleted by age today:", func(r database.SnapshotRetention) bool { return r.Restored == 0 && r.Today != 0 }},
		{"This data will be kept longer after the restore than today:", func(r database.SnapshotRetention) bool { return r.Restored != 0 && r.Restored != r.Today }},
		{"The snapshot keeps this data for a shorter time. The longer time of today stays:", func(r database.SnapshotRetention) bool { return r.Restored == r.Today }},
	} {
		title := group.title + "\n"
		for _, window := range windows {
			if group.in(window) {
				b.WriteString(title + "  - " + window.String() + "\n")
				title = ""
			}
		}
	}
	b.WriteString("Going on accepts these times. They do not promise that nothing is deleted: the restored server deletes what is older as soon as it starts, and a hold does not stop that. Old memory versions are also removed after 30 days whatever the time is, except the latest few of each file. Change the times on the running server:\n  crewship admin instance retention get\n  crewship admin instance retention set --ws <workspace> --chats-days <days or forever>\n")
	return b.String()
}

func serviceLines(services []database.SnapshotService) []string {
	var lines []string
	for _, service := range services {
		lines = append(lines, service.String())
	}
	return lines
}

// snapshotWorkAfter says how to let held work go in the older server.
func snapshotWorkAfter(work database.SnapshotWork) string {
	var b strings.Builder
	if len(work.Stopped) > 0 {
		b.WriteString("Unfinished work was ended and is shown as failed or interrupted. A mention of an agent that was not delivered may show the reason \"unknown\"; this restore is the reason.\n")
	}
	if len(work.Services) > 0 {
		b.WriteString("These services of crews stay stopped. Check the configuration of each one before you start it:\n")
		for _, line := range serviceLines(work.Services) {
			fmt.Fprintf(&b, "  - %s\n", line)
		}
		b.WriteString("  crewship crew service-states <crew>\n  crewship crew service-state <crew> <service> running <version>\n")
	}
	if len(work.Backups) > 0 {
		b.WriteString("These backup plans are switched off. Check what each one copies and where to, then switch it on:\n")
		for _, line := range work.Backups {
			fmt.Fprintf(&b, "  - %s\n", line)
		}
		b.WriteString("  crewship admin instance backup plans list\n  crewship admin instance backup plans update <id> --disabled=false\n")
	}
	if len(work.Schedules) > 0 {
		b.WriteString("These schedules are switched off. Check what each one does and when, then switch it on in the app:\n")
		for _, line := range work.Schedules {
			fmt.Fprintf(&b, "  - %s\n", line)
		}
	}
	if len(work.Holds) == 0 {
		return b.String()
	}
	b.WriteString("Automations are on hold. After the server starts, check what would run and resume one at a time:\n  crewship admin instance holds list\n")
	for _, key := range work.Holds {
		if key != "all" {
			fmt.Fprintf(&b, "  crewship admin instance holds resume %s\n", key)
		}
	}
	if work.HeldAll() {
		b.WriteString("Everything is on hold, so nothing runs before this one is resumed. It removes the other holds too:\n  crewship admin instance holds resume all\n")
	} else {
		b.WriteString("\"resume all\" would remove every hold at once.\n")
	}
	return b.String()
}

// snapshotAccessStop is the answer when a restore would bring old access back.
// It names what would return and the way on, never a secret.
func snapshotAccessStop(stop *database.SnapshotAccessError) error {
	var b strings.Builder
	fmt.Fprintf(&b, "restore stopped, the snapshot has not replaced the database: %v\n", stop)
	for _, item := range stop.Returns {
		fmt.Fprintf(&b, "  - %s\n", item)
	}
	b.WriteString(`Neither --yes nor --force overrides this.
The supported way on is forward: keep the current database and install a newer release that fixes the problem.
An instance backup taken before the upgrade can be recovered into a new data directory (crewship recover), but it
is not safe by itself: invitations, webhook addresses, public page links and open ports in it work again, and so do
old passwords. Keep that server isolated, incoming and outgoing, until an administrator has checked accounts,
passwords and rights and revoked every link that is not verified. Only then let people in, and automations last.`)
	return errors.New(b.String())
}

func init() {
	// Persistent here and nowhere else: every `db` subcommand — restore-snapshot,
	// migration-status, repair-ledger — is local-only by construction, so an
	// inherited flag is advertised on exactly the commands that honour it.
	// `admin` cannot do this; it mixes local-only and HTTP-only verbs.
	// localdb_flag_guard_test.go holds both halves of that rule.
	dbCmd.PersistentFlags().Bool("local", false, localOnlyFlagHelp)

	restoreSnapshotCmd.Flags().BoolVar(&restoreSnapshotList, "list", false, "list available snapshots and exit")
	restoreSnapshotCmd.Flags().BoolVar(&restoreSnapshotYes, "yes", false, "skip the confirmation prompt")
	restoreSnapshotCmd.Flags().BoolVar(&restoreSnapshotForce, "force", false,
		"restore even though the in-use check could not answer (corrupt or unreadable database); never overrides a database that IS in use")
	restoreSnapshotCmd.Flags().String("config", "", "Path to server configuration file (YAML), as passed to \"crewship start --config\"")
	restoreSnapshotCmd.Flags().String("data-dir", "", "Absolute installation data directory, with its database (same as start)")
	restoreSnapshotCmd.Flags().Bool("accept-kept-volumes", false, "with --yes: the volumes of crews that the snapshot does not have are kept only by the containers that the command names")
	restoreSnapshotCmd.Flags().Bool("composio-key-revoked", false, "confirm that the service has no Composio key and that every key it ever had is revoked in Composio, or that it never had one; --yes is not enough")
	restoreSnapshotCmd.Flags().Bool("skip-missing-files", false, "restore although none of the files to copy is where the configuration says; check the paths first")
	restoreSnapshotCmd.Flags().Bool("unknown-origin", false, "restore the named snapshot although it is not proven to be from before an upgrade")
	dbCmd.AddCommand(restoreSnapshotCmd)
	rootCmd.AddCommand(dbCmd)
}

// SQLite primary result codes we care about. Spelled out rather than
// imported from modernc.org/sqlite/lib: two integers are not worth pulling
// the generated C-translation package into the CLI's import graph.
const (
	sqliteBusy   = 5 // SQLITE_BUSY   — another connection holds a conflicting lock
	sqliteLocked = 6 // SQLITE_LOCKED — same, within the same process/shared cache
)

// dbProbeBusyTimeout bounds how long the lock probe waits for a conflicting
// lock to clear. Set explicitly and kept short on purpose: inheriting a
// default would be a lottery (internal/database.Open uses 30s, sized for a
// server riding out a background purge), and this is an interactive CLI —
// "is the DB busy right now" must answer in a blink, not stall the operator
// for half a minute before printing an error either way.
const dbProbeBusyTimeout = 250 * time.Millisecond

// dbProbeTimeout is the hard ceiling on the whole probe, so a pathological
// filesystem (stuck NFS, unresponsive fuse mount) cannot hang the CLI even
// if the busy timeout above never comes into play.
const dbProbeTimeout = 5 * time.Second

// databaseInUse reports whether another process currently has the SQLite
// database at dbPath open — the actual question `restore-snapshot` needs
// answered before it overwrites that file.
//
// It replaces a health-endpoint probe (localServerRunning, now deleted along
// with its last caller) that had no connection to dbPath whatsoever and was
// wrong in both directions: it
// refused to restore a sandbox database because an unrelated production
// instance answered on :8080, and — the dangerous half — it happily restored
// a database that a crewshipd on some other port was holding open, tearing
// the file under a live server. Widening /api/health to publish its database
// path is not the fix: that endpoint is unauthenticated, and the on-disk
// location of the credential store is not something to hand out pre-auth.
//
// The probe: open the file with locking_mode=EXCLUSIVE and try to start a
// write transaction on the short busy timeout above. If it succeeds we roll
// back and close immediately — the lock is a question, not a reservation; it
// is deliberately NOT held across the restore, since RestoreSnapshot works by
// renaming a staged file into place and wants no handle of ours on the DB.
//
// What this detects, precisely:
//
//   - Any other connection holding the WAL index (the -shm file) open, idle
//     or not. That is the live-crewshipd case: such a connection holds a
//     shared lock on the dead-man-switch byte until it closes, and
//     locking_mode=EXCLUSIVE needs that byte exclusively, so the probe gets
//     SQLITE_BUSY. Plain `BEGIN EXCLUSIVE` without the pragma is NOT enough
//     here — measured: against a held-open idle WAL connection it succeeds in
//     ~250µs, because in WAL mode it only contends with an in-flight writer.
//     That distinction is the whole reason for the pragma.
//   - Another writer mid-transaction, in any journal mode.
//
// What it does NOT detect, both measured rather than reasoned:
//
//   - An idle connection to a database in rollback-journal mode. It holds no
//     OS-level lock between transactions and is invisible to any lock-based
//     check. Crewship's own Open always sets WAL, so every crewshipd is
//     covered; a hand-rolled non-WAL connection from another tool is the gap.
//   - A connection that opened the file and has not executed a single
//     statement yet, in the specific case where opening it converted the
//     file from rollback-journal to WAL: the WAL index is not materialised
//     until the first read or write, so there is briefly nothing to collide
//     with. One statement — which a booting crewshipd runs long before an
//     operator reaches these commands — closes that window for good.
//
// In both gaps the "stop the server first" instruction in the command help is
// still doing real work; this probe narrows what the operator has to get
// right, it does not eliminate it.
//
// Closing the probe connection on a WAL database checkpoints and removes the
// -wal/-shm sidecars. That is harmless-to-helpful here: it folds committed
// frames into the main file before RestoreSnapshot copies it aside as
// .before-restore-*, so that rollback copy is complete rather than a stale
// pre-WAL image.
func databaseInUse(dbPath string) (bool, error) {
	// A file that does not exist cannot be held open, and sql.Open would
	// CREATE it — turning a read-only question into a side effect, and
	// leaving an empty DB behind on a fresh box. Answer from the stat.
	if _, err := os.Stat(dbPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		// Permissions, a directory in the way, a broken mount: a real
		// error, and emphatically not "a server is running".
		return false, fmt.Errorf("stat database file: %w", err)
	}

	// A killed server leaves a -wal file. The probe below would write it into
	// the database when it closes, and a restore that stops must not change
	// anything. So only ask for the lock that every open connection holds.
	if left, err := database.UnfinishedFiles(dbPath); err != nil {
		return false, err
	} else if left {
		return writerlease.SQLiteInUse(dbPath)
	}

	// Same naive path+"?"+pragmas concatenation internal/database.Open uses,
	// deliberately: if a data dir path containing "?" ever broke this DSN it
	// would already have broken every server connection, so the two must at
	// least agree on which file they mean.
	dsn := dbPath +
		"?_pragma=busy_timeout(" + strconv.FormatInt(dbProbeBusyTimeout.Milliseconds(), 10) + ")" +
		"&_pragma=locking_mode(EXCLUSIVE)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return false, fmt.Errorf("open database file: %w", err)
	}
	// In EXCLUSIVE locking mode SQLite keeps the file lock until the
	// connection is CLOSED — ROLLBACK alone does not give it back. So this
	// Close is what releases the database for the restore that follows, and
	// it must happen before we return, not at the end of the command.
	defer func() { _ = db.Close() }()
	// One connection: the probe is a single statement, and a pool would let
	// database/sql open a second handle that contends with our own lock.
	db.SetMaxOpenConns(1)

	ctx, cancel := context.WithTimeout(context.Background(), dbProbeTimeout)
	defer cancel()

	// sql.Open is lazy; Conn is where the file is actually opened and the
	// pragmas above run. A busy result can surface here as well as on the
	// BEGIN, so both sites classify it the same way.
	conn, err := db.Conn(ctx)
	if err != nil {
		if isSQLiteBusy(err) {
			return true, nil
		}
		return false, fmt.Errorf("connect to database file: %w", err)
	}
	defer func() { _ = conn.Close() }()

	if _, err := conn.ExecContext(ctx, "BEGIN EXCLUSIVE"); err != nil {
		if isSQLiteBusy(err) {
			return true, nil
		}
		// Corrupt file, not-a-database, disk I/O error: report it as what
		// it is. Reporting these as "a server is running" would send the
		// operator hunting for a process that does not exist.
		return false, fmt.Errorf("acquire exclusive lock: %w", err)
	}
	// Nothing else holds the database. Release at once — see above, the lock
	// was only ever the question.
	if _, err := conn.ExecContext(ctx, "ROLLBACK"); err != nil {
		return false, fmt.Errorf("release probe lock on %s: %w", dbPath, err)
	}
	return false, nil
}

// isSQLiteBusy reports whether err is SQLite refusing on lock contention, as
// opposed to any other failure. modernc.org/sqlite returns *sqlite.Error with
// the raw result code; extended codes pack the primary code in the low byte
// (e.g. SQLITE_BUSY_SNAPSHOT = 5 | 2<<8), so mask before comparing or a
// perfectly ordinary busy result reads as an unknown error.
func isSQLiteBusy(err error) bool {
	var serr *sqlite.Error
	if !errors.As(err, &serr) {
		return false
	}
	switch serr.Code() & 0xff {
	case sqliteBusy, sqliteLocked:
		return true
	}
	return false
}
