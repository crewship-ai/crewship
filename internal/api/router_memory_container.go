package api

import (
	"context"
	"strings"

	"github.com/moby/moby/client"
)

// memoryContainerFinder returns how memory writers locate a crew's running
// container, or nil when this server has no container runtime client.
func (r *Router) memoryContainerFinder() func(ctx context.Context, crewID, slug string) (string, error) {
	if r.dockerClient == nil {
		return nil
	}
	dcl := r.dockerClient
	return func(ctx context.Context, crewID, slug string) (string, error) {
		suffix := "-team-" + slug + "-" + crewID
		listed, err := dcl.ContainerList(ctx, client.ContainerListOptions{All: true})
		if err != nil {
			return "", err
		}
		for _, c := range listed.Items {
			// Only a RUNNING container can be exec'd into. A
			// stopped one matched the name and then failed the
			// tar with "container is not running", which told the
			// operator nothing about what to do (#1741).
			if c.State != "running" {
				continue
			}
			for _, n := range c.Names {
				if strings.HasSuffix(strings.TrimPrefix(n, "/"), suffix) {
					return c.ID, nil
				}
			}
		}
		return "", nil
	}
}
