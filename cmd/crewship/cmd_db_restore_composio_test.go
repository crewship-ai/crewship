//go:build !clionly

package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/database"
)

func setRestoreFlag(t *testing.T, name, value string) {
	t.Helper()
	before := restoreSnapshotCmd.Flags().Lookup(name).DefValue
	require.NoError(t, restoreSnapshotCmd.Flags().Set(name, value))
	t.Cleanup(func() { _ = restoreSnapshotCmd.Flags().Set(name, before) })
}

func TestRestoreSnapshotAsksAboutTheComposioKey(t *testing.T) {
	file := func(name, text string) string {
		path := filepath.Join(t.TempDir(), name)
		require.NoError(t, os.WriteFile(path, []byte(text), 0o600))
		return path
	}
	withKey, clean := file("key.yaml", "composio:\n  api_key: ak_file\n"), file("clean.yaml", "composio:\n  enabled: true\n")
	broken, quoting := file("broken.yaml", "composio: ["), file("quoting.yaml", "composio: ak_file\n")
	missing := filepath.Join(t.TempDir(), "missing.yaml")
	shared := database.SnapshotComposio{Before: true, Apps: 2, Keys: 1}
	nothing := database.SnapshotComposio{Before: true} // no counts, or no record at all
	for name, tc := range map[string]struct {
		composio       database.SnapshotComposio
		env, config    string
		yes, confirmed bool
		want, also     string
	}{
		"snapshot from after the change":        {env: "ak_env", config: broken},
		"no confirmation":                       {composio: shared, want: "--composio-key-revoked"},
		"yes is not enough":                     {composio: shared, yes: true, want: "--yes is not enough"},
		"nothing shared, no confirmation":       {composio: nothing, want: "--composio-key-revoked", also: "no configuration file was given"},
		"nothing shared, yes is not enough":     {composio: nothing, config: clean, yes: true, want: "--yes is not enough", also: clean},
		"nothing shared, broken file":           {composio: nothing, config: broken, yes: true, confirmed: true, want: "could not be read"},
		"nothing shared, no such file":          {composio: nothing, config: missing, yes: true, confirmed: true, want: "could not be read", also: missing},
		"nothing shared, key in the file":       {composio: nothing, config: withKey, yes: true, confirmed: true, want: "composio.api_key in " + withKey},
		"nothing shared, key in the variable":   {composio: nothing, env: "ak_env", yes: true, confirmed: true, want: "the variable COMPOSIO_API_KEY"},
		"only the server had a key before":      {composio: database.SnapshotComposio{Before: true, ServerKey: true}, yes: true, want: "--yes is not enough"},
		"file that cannot be read":              {composio: shared, config: broken, confirmed: true, want: "could not be read"},
		"an error does not quote the file":      {composio: shared, config: quoting, confirmed: true, want: "could not be read"},
		"key in the file":                       {composio: shared, config: withKey, confirmed: true, want: "composio.api_key in " + withKey},
		"key in the variable":                   {composio: shared, env: "ak_env", config: clean, confirmed: true, want: "the variable COMPOSIO_API_KEY"},
		"both are named":                        {composio: shared, env: "ak_env", config: withKey, confirmed: true, want: "the variable COMPOSIO_API_KEY and in composio.api_key in " + withKey},
		"an empty variable does not hide a key": {composio: shared, env: " ", config: withKey, confirmed: true, want: "composio.api_key in " + withKey},
		"confirmed":                             {composio: shared, config: clean, confirmed: true},
		"nothing shared, confirmed":             {composio: nothing, yes: true, confirmed: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("COMPOSIO_API_KEY", tc.env)
			confirm, yes := dbConfirm, restoreSnapshotYes
			t.Cleanup(func() { dbConfirm, restoreSnapshotYes = confirm, yes })
			dbConfirm = func(string) bool { t.Error("a question replaced the confirmation"); return true }
			restoreSnapshotYes = tc.yes
			setRestoreFlag(t, "config", tc.config)
			setRestoreFlag(t, "composio-key-revoked", strconv.FormatBool(tc.confirmed))
			var err error
			out := covCaptureAll(t, func() { err = checkComposioServerKey(restoreSnapshotCmd, tc.composio) })
			unchecked := tc.want == "" && tc.composio.Before && tc.config == ""
			require.Equal(t, unchecked, strings.Contains(out, "No configuration file was checked"), out)
			require.Equal(t, tc.env, os.Getenv("COMPOSIO_API_KEY"))
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.want)
			require.ErrorContains(t, err, tc.also)
			require.NotContains(t, err.Error(), "ak_")
		})
	}
	require.Empty(t, composioOffNotice(database.SnapshotComposio{}))
	require.Empty(t, composioNextSteps(database.SnapshotComposio{}, "/data/old.bak"))
	require.Contains(t, composioOffNotice(nothing), "Before you start it, remove that key")
	require.NotContains(t, composioOffNotice(nothing), "stay off")
	require.Contains(t, composioNextSteps(nothing, "/data/old.bak"), "systemd unit or compose file")
	require.NotContains(t, composioNextSteps(nothing, "/data/old.bak"), "are off")
	for _, want := range []string{"2 of them are off", "1 stored key(s) are gone", "still in the snapshot /data/old.bak", "saved itself is still there"} {
		require.Contains(t, composioNextSteps(shared, "/data/old.bak"), want)
	}
	require.Contains(t, composioOffNotice(shared), "2 connected Composio app(s) stay off, and 1 stored key(s)")
}

// The whole command: an upgrade that left no record of Composio still needs the
// configuration and the confirmation, and every stop leaves the database alone.
func TestRestoreSnapshotAcrossTheComposioChange(t *testing.T) {
	config := filepath.Join(t.TempDir(), "crewship.yaml")
	require.NoError(t, os.WriteFile(config, []byte("composio:\n  api_key: ak_file\n"), 0o600))
	for name, tc := range map[string]struct {
		config    string
		confirmed bool
		want      string
	}{
		"only yes":        {want: "--composio-key-revoked"},
		"key in the file": {config: config, confirmed: true, want: "composio.api_key in "},
		"no such file":    {config: config + ".gone", confirmed: true, want: "could not be read"},
		"confirmed":       {confirmed: true},
	} {
		t.Run(name, func(t *testing.T) {
			guardCLIState(t)
			for _, name := range []string{"CREWSHIP_SERVER", "CREWSHIP_PROFILE", "COMPOSIO_API_KEY"} {
				t.Setenv(name, "")
			}
			flagServer, flagProfile = "", ""
			cliCfg = &cli.CLIConfig{}
			dbPath := stageRestoreFixture(t)
			changeAccess(t, dbPath, `INSERT INTO _migrations VALUES (20261227183937, 'composio_own_keys', '2026-12-27')`)
			pinDeadPort(t)
			restoreSnapshotList, restoreSnapshotYes, restoreSnapshotForce = false, true, false
			t.Cleanup(func() { restoreSnapshotYes = false })
			setRestoreFlag(t, "config", tc.config)
			setRestoreFlag(t, "composio-key-revoked", strconv.FormatBool(tc.confirmed))

			before, err := os.ReadFile(dbPath)
			require.NoError(t, err)
			out := covCaptureAll(t, func() { err = restoreSnapshotCmd.RunE(restoreSnapshotCmd, nil) })
			require.NotContains(t, out, "ak_")
			if tc.want == "" {
				require.NoError(t, err, out)
				require.Equal(t, "snapshot", readMarker(t, dbPath))
				require.Contains(t, out, "Composio, what is left to do")
				require.Contains(t, out, "No configuration file was checked")
				return
			}
			require.ErrorContains(t, err, tc.want)
			require.NotContains(t, err.Error(), "ak_")
			after, err := os.ReadFile(dbPath)
			require.NoError(t, err)
			require.Equal(t, before, after)
			require.Equal(t, "live", readMarker(t, dbPath))
			copies, err := filepath.Glob(dbPath + ".before-restore-*")
			require.NoError(t, err)
			require.Empty(t, copies)
		})
	}
}
