//go:build !linux

package dockerutil

import (
	"context"
	"errors"

	"github.com/crewship-ai/crewship/internal/diskusage"
)

// PodmanDisk requires Linux socket credentials and mount tables.
func PodmanDisk(context.Context, string, string, string) (diskusage.Stats, error) {
	return diskusage.Stats{}, errors.New("Podman mount verification requires Linux")
}
