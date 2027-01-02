//go:build !clionly

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/crewship-ai/crewship/internal/database"
)

const composioKeyEnv = "COMPOSIO_API_KEY"

// composioOffNotice says what the older version starts without, and why its
// server must not have a Composio key.
func composioOffNotice(c database.SnapshotComposio) string {
	if !c.Before {
		return ""
	}
	var off string
	if c.Shared() {
		off = fmt.Sprintf("Changed by the upgrade and kept: %d connected Composio app(s) stay off, and %d stored key(s) that may be copies of a shared key are left out. The snapshot itself still has them.\n", c.Apps, c.Keys)
	}
	return off + `The older version uses COMPOSIO_API_KEY or composio.api_key for every workspace without a key of its own. Before you start it, remove that key from the configuration of the server and revoke it in Composio, with every earlier one. A key that a workspace saved itself stays.
`
}

// composioNextSteps is what is left to do after the restore.
func composioNextSteps(c database.SnapshotComposio, snapshot string) string {
	if !c.Before {
		return ""
	}
	steps := `Composio, what is left to do:
  1. Before you start the older version, check that COMPOSIO_API_KEY and composio.api_key are gone from everything that starts the server, also from its systemd unit or compose file.
`
	if !c.Shared() {
		return steps
	}
	return steps + fmt.Sprintf(`  2. Start it. In each workspace without a key of its own, save one from its own Composio project. A key that a workspace saved itself is still there.
  3. Connect the apps of the agents again: %d of them are off. Set the default connector again where there was one.
%d stored key(s) are gone from the database but not lost: their values are still in the snapshot %s. Do not use them again, revoke them in Composio.
`, c.Apps, c.Keys, snapshot)
}

// checkComposioServerKey stops every restore to a version that would use a
// Composio key of the server for all workspaces, until the configuration is
// read and has none, and somebody confirms the rest. What the upgrade found is
// no proof that there was no key: it saw neither the configuration file nor the
// past of the service. The configuration may be read wrong or be another one
// than the service has, so the confirmation is always needed as well.
func checkComposioServerKey(cmd *cobra.Command, c database.SnapshotComposio) error {
	if !c.Before {
		return nil
	}
	configFile, _ := cmd.Flags().GetString("config")
	key, inEnv := os.LookupEnv(composioKeyEnv)
	var found []string
	if strings.TrimSpace(key) != "" {
		found = append(found, "the variable "+composioKeyEnv)
	}
	// Any value of the variable, a space too, hides the one in the file.
	if inEnv {
		_ = os.Unsetenv(composioKeyEnv)
		defer func() { _ = os.Setenv(composioKeyEnv, key) }()
	}
	cfg, err := loadPagesServerConfig(configFile)
	if err != nil {
		// Other errors can quote the file, and with it a key.
		why := "it is not valid. The details are left out, because they can contain a secret"
		var path *fs.PathError
		if errors.As(err, &path) {
			why = path.Error()
		}
		return fmt.Errorf("restore stopped, the database was not changed: the configuration of the server could not be read, so nothing says whether it still has a Composio key: %s", why)
	}
	if strings.TrimSpace(cfg.Composio.APIKey) != "" {
		found = append(found, "composio.api_key in "+configFile)
	}
	if len(found) > 0 {
		return fmt.Errorf("restore stopped, the database was not changed: a Composio key is set in %s, and the older version would use it for every workspace. Remove it from the configuration of the server, revoke it in Composio and run this again", strings.Join(found, " and in "))
	}
	if confirmed, _ := cmd.Flags().GetBool("composio-key-revoked"); confirmed {
		if configFile == "" {
			fmt.Println("No configuration file was checked for a Composio key: none was given with --config. If the server has one, look there for composio.api_key before you start the older version.")
		}
		return nil
	}
	looked := "the environment of this command and " + configFile
	if configFile == "" {
		looked = "the environment of this command; no configuration file was given with --config"
	}
	return errors.New("restore stopped, the database was not changed: the older version would use a Composio key of the server for every workspace. None was found in " + looked +
		". Check what starts the service too, then confirm with --composio-key-revoked that the service has no Composio key and that every key it ever had is revoked in Composio, or that it never had one. --yes is not enough")
}
