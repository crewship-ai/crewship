//go:build !clionly

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/crewship-ai/crewship/internal/database"
	"github.com/spf13/cobra"
)

// useDataDirFlag makes --data-dir name the whole installation, as it does for
// start: its database, its keys and its files. It stops when the environment
// names another installation or database, because these commands replace files.
// The returned function puts the environment back.
func useDataDirFlag(cmd *cobra.Command) (func(), error) {
	flag, _ := cmd.Flags().GetString("data-dir")
	if strings.TrimSpace(flag) == "" {
		return func() {}, nil
	}
	root, err := database.ResolveDataDirRoot(flag)
	if err != nil {
		return nil, err
	}
	for _, name := range []string{"CREWSHIP_HOME", "CREWSHIP_DATA_DIR"} {
		if named := strings.TrimSpace(os.Getenv(name)); named != "" && !samePath(named, root) {
			return nil, fmt.Errorf(`nothing was changed: two different installations are named
  --data-dir: %s
  %s: %s
Name only the one that the server uses`, root, name, named)
		}
	}
	if dsn := strings.TrimSpace(os.Getenv("DATABASE_URL")); dsn != "" {
		derived := (&database.DataDir{Root: root}).DatabasePath()
		if named := dsnFilePath(dsn); !samePath(named, derived) {
			return nil, fmt.Errorf(`nothing was changed: two different databases are named
  --data-dir: %s
  DATABASE_URL: %s
Leave out the one that the server does not use. When it really keeps its database outside its data directory,
set DATABASE_URL and CREWSHIP_DATA_DIR as the server has them, and leave out --data-dir`, derived, named)
		}
	}
	var undo []func()
	for _, name := range []string{"CREWSHIP_HOME", "CREWSHIP_DATA_DIR"} {
		previous, existed := os.LookupEnv(name)
		undo = append(undo, func() {
			if existed {
				_ = os.Setenv(name, previous)
			} else {
				_ = os.Unsetenv(name)
			}
		})
		if err := os.Setenv(name, root); err != nil {
			return nil, err
		}
	}
	return func() {
		for _, f := range undo {
			f()
		}
	}, nil
}

// samePath compares two paths through links. The last part need not exist.
func samePath(a, b string) bool {
	real := func(path string) string {
		if abs, err := filepath.Abs(path); err == nil {
			path = abs
		}
		if whole, err := filepath.EvalSymlinks(path); err == nil {
			return whole
		}
		if dir, err := filepath.EvalSymlinks(filepath.Dir(path)); err == nil {
			return filepath.Join(dir, filepath.Base(path))
		}
		return filepath.Clean(path)
	}
	return real(a) == real(b)
}
