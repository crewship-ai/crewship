package docker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/moby/moby/client"
)

// KeptCrewVolume is a home or tools volume of a crew that an older server will
// not know. KeptBy is the container outside of Crewship that keeps it.
type KeptCrewVolume struct {
	Name, CrewID, Kind, KeptBy string
}

// CrewVolumeKeep is what one engine says about the volumes of crews.
type CrewVolumeKeep struct {
	Runtime, Host string
	// Known is true when the engine has anything of this installation. Without
	// it an empty list says nothing: it can be another engine.
	Known   bool
	Volumes []KeptCrewVolume
	Image   string // the smallest local image, for a container that keeps a volume
}

// InspectCrewVolumes reads the engine that the server would use. all are the
// crews of this installation, lost the ones that the older server will not
// know. It changes nothing. An incomplete answer is an error.
func InspectCrewVolumes(ctx context.Context, all, lost []string) (CrewVolumeKeep, error) {
	detected, err := Detect(ctx)
	if err != nil {
		return CrewVolumeKeep{}, err
	}
	cli, err := client.New(client.FromEnv, client.WithHost(detected.Host))
	if err != nil {
		return CrewVolumeKeep{}, err
	}
	runtime := &cleanupRuntime{client: cli}
	defer runtime.Close()
	keep, err := runtime.crewVolumeKeep(ctx, all, lost)
	keep.Runtime, keep.Host = detected.Runtime, detected.Host
	return keep, err
}

func (r *cleanupRuntime) crewVolumeKeep(ctx context.Context, all, lost []string) (CrewVolumeKeep, error) {
	var keep CrewVolumeKeep
	volumes, err := r.client.VolumeList(ctx, client.VolumeListOptions{Filters: make(client.Filters).Add("label", "managed-by=crewship")})
	if err != nil {
		return keep, fmt.Errorf("list crew volumes: %w", err)
	}
	if len(volumes.Warnings) > 0 {
		return keep, errors.New("incomplete crew volume inventory")
	}
	containers, err := r.client.ContainerList(ctx, client.ContainerListOptions{All: true})
	if err != nil {
		return keep, fmt.Errorf("list containers: %w", err)
	}
	for _, c := range containers.Items {
		keep.Known = keep.Known || slices.Contains(all, c.Labels[crewCrewIDLabel])
	}
	for _, listed := range volumes.Items {
		v, ok := crewVolumeFrom(listed, "")
		if !ok {
			continue
		}
		keep.Known = keep.Known || slices.Contains(all, v.CrewID)
		if !slices.Contains(lost, v.CrewID) {
			continue
		}
		kept := KeptCrewVolume{Name: v.Name, CrewID: v.CrewID, Kind: v.Kind}
		for _, c := range containers.Items {
			mounted := false
			for _, mount := range c.Mounts {
				mounted = mounted || mount.Name == v.Name
			}
			if !mounted || ownContainer(c.Names, c.Labels) {
				continue
			}
			found, err := r.client.ContainerInspect(ctx, c.ID, client.ContainerInspectOptions{})
			if err != nil {
				return keep, fmt.Errorf("inspect the container of %s: %w", v.Name, err)
			}
			if found.Container.HostConfig == nil || found.Container.HostConfig.AutoRemove || len(c.Names) == 0 {
				continue
			}
			kept.KeptBy = strings.TrimPrefix(c.Names[0], "/")
			break
		}
		keep.Volumes = append(keep.Volumes, kept)
	}
	slices.SortFunc(keep.Volumes, func(a, b KeptCrewVolume) int { return strings.Compare(a.Name, b.Name) })
	if slices.ContainsFunc(keep.Volumes, func(v KeptCrewVolume) bool { return v.KeptBy == "" }) {
		images, err := r.client.ImageList(ctx, client.ImageListOptions{})
		if err != nil {
			return keep, fmt.Errorf("list images: %w", err)
		}
		size := int64(0)
		for _, image := range images.Items {
			for _, tag := range image.RepoTags {
				// The server cleans its own images.
				if tag == "<none>:<none>" || strings.Contains(tag, "crewship") || keep.Image != "" && image.Size >= size {
					continue
				}
				keep.Image, size = tag, image.Size
			}
		}
	}
	return keep, nil
}

// ownContainer reports whether the server may remove a container itself.
func ownContainer(names []string, labels map[string]string) bool {
	if labels["managed-by"] == "crewship" {
		return true
	}
	for label := range labels {
		if strings.HasPrefix(label, "crewship") {
			return true
		}
	}
	return slices.ContainsFunc(names, func(name string) bool { return strings.HasPrefix(strings.TrimPrefix(name, "/"), "crewship") })
}
