//go:build !clionly

package main

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/cli"
	"github.com/crewship-ai/crewship/internal/provider/docker"
	"github.com/stretchr/testify/require"
)

// The older server deletes the volumes of crews that it does not know, so the
// restore needs proof that something keeps them.
func TestRestoreSnapshotStopsUntilCrewVolumesAreKept(t *testing.T) {
	guardCLIState(t)
	open := []docker.KeptCrewVolume{{Name: "home-new", CrewID: "new", Kind: "crew-home"}, {Name: "home-back", CrewID: "back", Kind: "crew-home", KeptBy: "keep-home-back"}}
	kept := []docker.KeptCrewVolume{{Name: "home-new", CrewID: "new", Kind: "crew-home", KeptBy: "keep-home-new"}, open[1]}
	replacement := kept[0]
	replacement.KeptBy = "replacement"
	const set = `INSERT INTO crews(id,slug) VALUES('same','same'),('back','back'),('new','new'),('gone','gone'); UPDATE crews SET deleted_at='2026-12-26' WHERE id='gone'`
	for _, tc := range []struct {
		name    string
		crews   string // in the current database
		answers []docker.CrewVolumeKeep
		err     error
		flags   []string
		refuse  string // the question that the person refuses
		never   bool   // no server with this database looked for an engine
		want    []string
	}{
		{name: "no crew is lost", crews: `INSERT INTO crews(id,slug) VALUES('same','same')`},
		{name: "not kept", crews: set, answers: []docker.CrewVolumeKeep{{Known: true, Runtime: "docker", Host: "unix:///d.sock", Volumes: open, Image: "alpine:3"}},
			flags: []string{"yes", "accept-kept-volumes"},
			want:  []string{"home-new of new", `docker --host 'unix:///d.sock' create --name 'keep-home-new' -v 'home-new:/keep:ro,nocopy' 'alpine:3' true`, "not a backup"}},
		{name: "podman", crews: set, answers: []docker.CrewVolumeKeep{{Known: true, Runtime: "podman", Host: "unix:///p.sock", Volumes: open}}, want: []string{"podman --url 'unix:///p.sock' create"}},
		{name: "the engine does not answer", crews: set, err: errors.New("no socket"), flags: []string{"yes", "force", "accept-kept-volumes"}, want: []string{"no socket", "No option skips this check", "back (back)", "new (new)"}},
		{name: "another engine", crews: set, answers: []docker.CrewVolumeKeep{{Host: "unix:///d.sock"}}, want: []string{"nothing of this installation"}},
		{name: "the server never used one", crews: set, never: true, err: errors.New("no socket"), flags: []string{"yes"}},
		{name: "nor is there anything of it", crews: set, never: true, answers: []docker.CrewVolumeKeep{{Host: "unix:///d.sock"}}, flags: []string{"yes"}},
		{name: "without a record, but there are volumes", crews: set, never: true, answers: []docker.CrewVolumeKeep{{Known: true, Volumes: open}}, flags: []string{"yes", "accept-kept-volumes"}, want: []string{"home-new of new"}},
		{name: "kept, yes is not enough", crews: set, answers: []docker.CrewVolumeKeep{{Known: true, Volumes: kept}}, flags: []string{"yes"}, want: []string{"--accept-kept-volumes"}},
		{name: "kept, the person refuses", crews: set, answers: []docker.CrewVolumeKeep{{Known: true, Volumes: kept}}, refuse: "leave these containers", want: []string{"aborted"}},
		{name: "kept and agreed", crews: set, answers: []docker.CrewVolumeKeep{{Known: true, Volumes: kept}}},
		{name: "kept and agreed in a script", crews: set, answers: []docker.CrewVolumeKeep{{Known: true, Volumes: kept}}, flags: []string{"yes", "accept-kept-volumes"}},
		{name: "a different container keeps the volume", crews: set, want: []string{"volume holders changed"},
			answers: []docker.CrewVolumeKeep{{Known: true, Volumes: kept}, {Known: true, Volumes: []docker.KeptCrewVolume{replacement, kept[1]}}}},
		{name: "the same names on another engine", crews: set, flags: []string{"yes", "accept-kept-volumes"}, want: []string{"volume holders changed"},
			answers: []docker.CrewVolumeKeep{{Known: true, Host: "unix:///first.sock", Volumes: kept}, {Known: true, Host: "unix:///second.sock", Volumes: kept}}},
		{name: "only the order changed", crews: set, flags: []string{"yes", "accept-kept-volumes"},
			answers: []docker.CrewVolumeKeep{{Known: true, Volumes: kept}, {Known: true, Volumes: []docker.KeptCrewVolume{kept[1], kept[0]}}}},
		{name: "new volume after yes", crews: set, flags: []string{"yes"}, want: []string{"volume holders changed"},
			answers: []docker.CrewVolumeKeep{{Known: true}, {Known: true, Volumes: kept}}},
		{name: "one volume disappeared", crews: set, flags: []string{"yes", "accept-kept-volumes"}, want: []string{"volume holders changed"},
			answers: []docker.CrewVolumeKeep{{Known: true, Volumes: kept}, {Known: true, Volumes: kept[1:]}}},
		{name: "removed while the files were copied", crews: set, flags: []string{"yes", "accept-kept-volumes"}, want: []string{"home-new of new"},
			answers: []docker.CrewVolumeKeep{{Known: true, Volumes: kept}, {Known: true, Volumes: open}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CREWSHIP_SERVER", "")
			t.Setenv("CREWSHIP_PROFILE", "")
			flagServer, flagProfile = "", ""
			cliCfg = &cli.CLIConfig{}
			dbPath := stageRestoreFixture(t)
			pinDeadPort(t)
			snapshots, err := filepath.Glob(dbPath + ".pre-migrate-*.bak")
			require.NoError(t, err)
			require.Len(t, snapshots, 1)
			for _, path := range []string{dbPath, snapshots[0]} {
				changeAccess(t, path, `ALTER TABLE crews ADD COLUMN deleted_at TEXT`)
			}
			changeAccess(t, snapshots[0], `INSERT INTO crews(id,slug,deleted_at) VALUES('same','same',NULL),('back','back','2026-11-01')`)
			changeAccess(t, dbPath, tc.crews+`; CREATE TABLE IF NOT EXISTS resource_cleanup_scans(instance_id TEXT, complete INTEGER)`)
			if !tc.never {
				changeAccess(t, dbPath, `INSERT INTO resource_cleanup_scans VALUES('i',0)`)
			}

			inspect, confirm, asked := inspectCrewVolumes, dbConfirm, 0
			reset := func() {
				restoreSnapshotList, restoreSnapshotYes, restoreSnapshotForce = false, false, false
				_ = restoreSnapshotCmd.Flags().Set("accept-kept-volumes", "false")
			}
			t.Cleanup(func() { inspectCrewVolumes, dbConfirm = inspect, confirm; reset() })
			reset()
			for _, name := range tc.flags {
				require.NoError(t, restoreSnapshotCmd.Flags().Set(name, "true"))
			}
			inspectCrewVolumes = func(_ context.Context, all, lost []string) (docker.CrewVolumeKeep, error) {
				if len(lost) == len(all) { // the list of what to copy
					return docker.CrewVolumeKeep{Known: tc.err == nil, Runtime: "docker", Volumes: []docker.KeptCrewVolume{{Name: "home-same"}, {Name: "home-new"}}}, tc.err
				}
				require.Equal(t, []string{"back", "new"}, lost, "a crew that was brought back counts, a deleted one does not")
				require.ElementsMatch(t, []string{"same", "back", "new", "gone"}, all)
				asked++
				if tc.err != nil {
					return docker.CrewVolumeKeep{}, tc.err
				}
				return tc.answers[min(asked, len(tc.answers))-1], nil
			}
			dbConfirm = func(question string) bool { return tc.refuse == "" || !strings.Contains(question, tc.refuse) }
			out := covCaptureAll(t, func() { err = restoreSnapshotCmd.RunE(restoreSnapshotCmd, nil) })
			if len(tc.want) > 0 {
				for _, want := range tc.want {
					require.ErrorContains(t, err, want)
				}
				require.Equal(t, "live", readMarker(t, dbPath))
				left, err := filepath.Glob(dbPath + ".before-restore-*")
				require.NoError(t, err)
				require.Empty(t, left)
				return
			}
			require.NoError(t, err, out)
			require.Equal(t, "snapshot", readMarker(t, dbPath))
			switch {
			case tc.never:
				require.NotContains(t, out, "volume home-same")
				require.NotContains(t, out, "docker volume ls")
			case tc.crews == set:
				require.Contains(t, out, "  - the docker volume home-new\n  - the docker volume home-same\n")
			}
			if tc.crews == set {
				require.Equal(t, 2, asked, "asked again right before the swap")
			} else {
				require.Zero(t, asked)
			}
		})
	}
}
