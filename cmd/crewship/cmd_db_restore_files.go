//go:build !clionly

package main

import (
	"errors"
	"fmt"
	"strings"

	"github.com/crewship-ai/crewship/internal/config"
	"github.com/crewship-ai/crewship/internal/database"
	"github.com/spf13/cobra"
)

// snapshotFileOptions reads where the server keeps its files, from the same
// configuration as the server. The place of the database says nothing about it.
func snapshotFileOptions(cmd *cobra.Command) (database.SnapshotFileOptions, error) {
	configFile, _ := cmd.Flags().GetString("config")
	dataDir, _ := cmd.Flags().GetString("data-dir")
	checked, _ := cmd.Flags().GetBool("skip-missing-files")
	options := database.SnapshotFileOptions{MissingChecked: checked}
	root, err := database.ResolveDataDirRoot(dataDir)
	if err != nil {
		return options, err
	}
	cfg, err := loadPagesServerConfig(configFile)
	if err != nil {
		return options, fmt.Errorf("load server configuration: %w", err)
	}
	if _, err := config.ResolvePaths(cfg, root, ""); err != nil {
		return options, err
	}
	options.Storage, options.Memory, options.Pages = cfg.Storage.BasePath, cfg.Storage.MemoryRoot, cfg.Storage.PageProjectsPath
	return options, nil
}

// snapshotFilesStop says how to go on when files cannot be copied aside.
func snapshotFilesStop(err error) error {
	var store *database.SnapshotStoreError
	if !errors.As(err, &store) {
		return fmt.Errorf("restore stopped, the database was not changed: %w", err)
	}
	return fmt.Errorf(`restore stopped, the database was not changed: %w
The older server deletes these files when it starts, so they have to be copied first. Say where the server keeps its files:
  crewship db restore-snapshot --data-dir <data directory of the server> --config <its configuration file> --local
"crewship paths" with the same options shows the paths. When the paths are right and the files are really gone,
go on with --skip-missing-files`, err)
}

// snapshotFilesReport says which files are copied. Before the question the copy
// does not exist yet.
func snapshotFilesReport(files database.SnapshotFiles, done bool) string {
	var b strings.Builder
	names := func(title string, lines []string) {
		if len(lines) == 0 {
			return
		}
		fmt.Fprintf(&b, "%s (%d):\n", title, len(lines))
		for i, line := range lines {
			if i == 20 {
				fmt.Fprintf(&b, "  - and %d more\n", len(lines)-i)
				break
			}
			fmt.Fprintf(&b, "  - %s\n", line)
		}
	}
	if files.Files > 0 {
		if done {
			fmt.Fprintf(&b, "%d file(s), %s, that the older server can delete were copied to %s\n", files.Files, humanBytes(files.Bytes), files.Dir)
		} else {
			fmt.Fprintf(&b, "The older server deletes files that the snapshot does not know, and old versions of pages. %d file(s), %s, will be copied beside the database first:\n", files.Files, humanBytes(files.Bytes))
		}
		for _, item := range files.Items {
			fmt.Fprintf(&b, "  - %s: %d\n", item.Kind, item.Count)
		}
	}
	names("These files are named by the current database and are already gone, so they cannot be copied", files.Missing)
	names("These files were copied as they are, but their content is not what the database says", files.Damaged)
	names("These are not ordinary files and are not copied", files.Links)
	if files.NoFile > 0 {
		fmt.Fprintf(&b, "%d attachment(s) of the snapshot have no file today. They will be listed and will not open.\n", files.NoFile)
	}
	if !done {
		b.WriteString("Pictures of people and logos stay as they are today. The restore does not bring older ones back.\n")
	}
	return b.String()
}
