package docker

import (
	"context"

	"github.com/moby/moby/client"
)

// PingRuntime asks the Docker API the provider dials whether it answers,
// returning the runtime's own error (for example an unreachable socket
// proxy). It uses the Ping endpoint the provider already calls at start.
func (p *Provider) PingRuntime(ctx context.Context) error {
	_, err := p.client.Ping(ctx, client.PingOptions{})
	return err
}
