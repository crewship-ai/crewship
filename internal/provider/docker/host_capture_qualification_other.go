//go:build !linux

package docker

import (
	"context"

	"github.com/crewship-ai/crewship/internal/provider"
)

func (*Provider) QualifyHostCapture(context.Context, string) (provider.HostCapture, error) {
	return provider.HostCapture{}, nil
}
