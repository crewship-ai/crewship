//go:build !clionly

package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/config"
	"github.com/crewship-ai/crewship/internal/database"
	"github.com/spf13/cobra"
)

// lostWorkNotice says before the question, and also with --yes, what nobody can
// bring back after the restore, and how to be able to.
func lostWorkNotice(cmd *cobra.Command, dbPath, snapshot string, damaged []string, filesMissing bool) string {
	if database.UpgradeNeverServed(cmdContext(cmd), dbPath, snapshot) {
		return "The upgrade stopped before the newer version could start, so there is no work in it to lose. You need no backup of it.\n"
	}
	var b strings.Builder
	b.WriteString(`IMPORTANT: this version has no command that brings the work since the upgrade back after the restore.
  - A later upgrade goes on from the state of the older server. It does not merge the replaced database into it.
  - The replaced database and the copied files stay, but they are not an instance backup. Do not put them back by hand:
    access that somebody revoked since would work again.
If the newer version never ran after the upgrade, there is no such work and you can go on.
If it ran, stop here, start it and make an instance backup first, to be able to recover that work:
  crewship admin instance backups run --scope instance --recipient <age public key> --wait
A backup needs the running server. If the newer version ran and does not start any more, none can be made now. Then copy
all of this while the server is stopped, before you go on, only to keep it. Do not start that copy: it can send messages
and run routines by itself. Write to us and we help you with it:
`)
	for _, place := range whatToCopy(cmd, dbPath) {
		fmt.Fprintf(&b, "  - %s\n", place)
	}
	if len(damaged) > 0 {
		b.WriteString("The database is damaged, so also a backup that is made now can be incomplete. Its report says what is missing.\n")
	}
	if filesMissing {
		b.WriteString("Some files are missing already, so no backup that is made now can have them.\n")
	}
	return b.String()
}

// whatToCopy names everything that this server keeps, by path and by volume.
func whatToCopy(cmd *cobra.Command, dbPath string) []string {
	places := []string{filepath.Dir(dbPath)}
	add := func(path string) {
		if !filepath.IsAbs(path) {
			return
		}
		for _, place := range places {
			if inside, err := filepath.Rel(place, path); err == nil && filepath.IsLocal(inside) {
				return
			}
		}
		places = append(places, filepath.Clean(path))
	}
	configFile, _ := cmd.Flags().GetString("config")
	dataDir, _ := cmd.Flags().GetString("data-dir")
	unknown := false
	root, err := database.ResolveDataDirRoot(dataDir)
	if err == nil {
		add(root) // the key of the server is there
		cfg, loadErr := loadPagesServerConfig(configFile)
		if err = loadErr; err == nil {
			var resolved *config.ResolvedPaths
			if resolved, err = config.ResolvePaths(cfg, root, ""); err == nil {
				var names []string
				for name := range resolved.Paths {
					if name != "database" && name != "ipc.socket_path" {
						names = append(names, name)
					}
				}
				slices.Sort(names)
				for _, name := range names {
					add(resolved.Paths[name])
				}
				add(cfg.Storage.PageProjectsPath)
			}
		}
	}
	unknown = err != nil
	if configFile != "" {
		if path, err := filepath.Abs(configFile); err == nil {
			add(path)
		}
	}
	if unknown {
		places = append(places, "every other folder where the server keeps files: the configuration could not be read, see \"crewship paths\"")
	}
	places = append(places, "the environment or the secret store with NEXTAUTH_SECRET and ENCRYPTION_KEY, when the server gets them from there")
	return append(places, volumesToCopy(cmdContext(cmd), dbPath)...)
}

func volumesToCopy(ctx context.Context, dbPath string) []string {
	_, all, err := database.LostCrews(dbPath, dbPath)
	if err == nil && len(all) == 0 {
		return nil
	}
	if used, usedErr := database.UsedContainers(dbPath); usedErr == nil && !used {
		return nil
	}
	const ask = `the volumes of the crews. They could not be listed now: docker volume ls --filter label=managed-by=crewship (or podman)`
	if err != nil {
		return []string{ask}
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	found, err := inspectCrewVolumes(ctx, all, all)
	if err != nil || !found.Known {
		return []string{ask}
	}
	var names []string
	for _, volume := range found.Volumes {
		names = append(names, fmt.Sprintf("the %s volume %s", found.Runtime, volume.Name))
	}
	slices.Sort(names)
	return names
}

// replacedDatabaseNotice says what else belongs to the replaced database. A
// healthy one can have a -wal file too, when it could not be written into it.
func replacedDatabaseNotice(previous string, damaged bool) string {
	var b strings.Builder
	if damaged {
		b.WriteString("That copy is damaged as the database was. Do not delete it.\n")
	}
	if _, err := os.Stat(previous + "-wal"); err == nil {
		fmt.Fprintf(&b, "Its last changes are in %s-wal. Keep both files together, one without the other loses work.\n", previous)
	}
	return b.String()
}

// suspendedAccountsNotice says how to let those people in again. The older
// version has no command for it that works without a running server.
func suspendedAccountsNotice(accounts int) string {
	if accounts == 0 {
		return ""
	}
	return fmt.Sprintf(`Suspended by the upgrade and kept so: %d account(s), without the password they had. The older version keeps them out too.
Check each person before you let them in. Keep this newer program: with the server stopped, run it on the restored database:
  %s
Then upgrade as soon as you can: the older version hands the link that sets a first password to whoever adds a person to a workspace.
`, accounts, database.RestoreAccountCommand)
}

// endedLinksNotice says which invitations and links are left out.
func endedLinksNotice(ended database.SnapshotEndedLinks) string {
	if ended == (database.SnapshotEndedLinks{}) {
		return ""
	}
	return fmt.Sprintf(`Ended by the upgrade and not restored: %d invitation(s) and %d account setup link(s) that nobody had used. Invite those people again.
`, ended.Invitations, ended.Links)
}

// keptChatsNotice says which part of the snapshot is not taken as it is.
func keptChatsNotice(chats database.SnapshotChats) string {
	if len(chats.Chats) == 0 {
		return ""
	}
	return fmt.Sprintf(`Changed by the upgrade and kept: %d chat(s) used for a private artifact stay private, and %d person(s) that the snapshot has in them stay out.
In the older version do not add a person to such a chat. It would close the chat for everybody, also for its author.
`, len(chats.Chats), chats.People)
}
