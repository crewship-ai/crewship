//go:build !clionly

package main

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/crewship-ai/crewship/internal/database"
	"github.com/crewship-ai/crewship/internal/provider/docker"
	"github.com/spf13/cobra"
)

// inspectCrewVolumes is replaced by tests.
var inspectCrewVolumes = docker.InspectCrewVolumes

// Keep the identities behind the confirmation, independently of how the
// engine orders its response or the prompt formats it.
type volumeHolder struct {
	docker.KeptCrewVolume
	slug, runtime, host string
}

type volumeHolders []volumeHolder

func (holders volumeHolders) String() string {
	var lines strings.Builder
	for _, v := range holders {
		fmt.Fprintf(&lines, "  - %s of %s, kept by the container %s\n", v.Name, v.slug, v.KeptBy)
	}
	return lines.String()
}

// checkCrewVolumes stops a restore after which the older server would delete
// the home and tools volumes of crews that the snapshot does not have. It
// returns what keeps them. Agreeing to the loss is not enough.
func checkCrewVolumes(cmd *cobra.Command, dbPath, snapshot string) (volumeHolders, error) {
	lost, all, err := database.LostCrews(dbPath, snapshot)
	if err != nil {
		return nil, fmt.Errorf("restore stopped, the database was not changed: %w", err)
	}
	if len(lost) == 0 {
		return nil, nil
	}
	configFile, _ := cmd.Flags().GetString("config")
	if cfg, err := loadPagesServerConfig(configFile); err == nil && cfg.Container.Provider == "apple" {
		return nil, nil // the older server deletes no volumes there
	}
	names, ids := map[string]string{}, make([]string, 0, len(lost))
	var crews strings.Builder
	for _, crew := range lost {
		names[crew.ID] = crew.Slug
		ids = append(ids, crew.ID)
		fmt.Fprintf(&crews, "  - %s (%s)\n", crew.Slug, crew.ID)
	}
	ctx, cancel := context.WithTimeout(cmdContext(cmd), 30*time.Second)
	defer cancel()
	keep, err := inspectCrewVolumes(ctx, all, ids)
	if err != nil || !keep.Known {
		used, usedErr := database.UsedContainers(dbPath)
		if usedErr != nil {
			return nil, fmt.Errorf("restore stopped, the database was not changed: %w", usedErr)
		}
		if !used {
			return nil, nil // no server with this database ever looked for an engine
		}
	}
	if err == nil && !keep.Known {
		err = fmt.Errorf("the container engine at %s has nothing of this installation, so it can be another one", keep.Host)
	}
	if err != nil {
		return nil, fmt.Errorf(`restore stopped, the database was not changed: the volumes of crews could not be checked: %w
The snapshot does not have these crews, and the older server deletes the volumes of such crews:
%sRun the command as the user of the server, with the engine of the server running and with the same DOCKER_HOST.
Or start the newer version again and delete the crews that nobody needs. No option skips this check`, err, crews.String())
	}
	var kept volumeHolders
	var open, commands strings.Builder
	tool := "docker --host"
	if keep.Runtime == "podman" {
		tool = "podman --url"
	}
	image := keep.Image
	if image == "" {
		image = "<any local image>"
	}
	for _, v := range keep.Volumes {
		if v.KeptBy != "" {
			kept = append(kept, volumeHolder{v, names[v.CrewID], keep.Runtime, keep.Host})
			continue
		}
		fmt.Fprintf(&open, "  - %s of %s\n", v.Name, names[v.CrewID])
		fmt.Fprintf(&commands, "  %s '%s' create --name 'keep-%s' -v '%s:/keep:ro,nocopy' '%s' true\n", tool, keep.Host, v.Name, v.Name, image)
	}
	if open.Len() > 0 {
		return nil, fmt.Errorf(`restore stopped, the database was not changed: the snapshot does not have the crews of these volumes, and the older server deletes such volumes, some as soon as it starts:
%sThey hold what the agents installed and saved in their home folder. Keep every one with a container that never runs, then run this command again:
%sThis is not a backup. Leave the containers there until you are back on the newer version.
Or start the newer version again and delete the crews that nobody needs. No option skips this check`, open.String(), commands.String())
	}
	// Volume names are unique within one engine.
	slices.SortFunc(kept, func(a, b volumeHolder) int { return strings.Compare(a.Name, b.Name) })
	return kept, nil
}
