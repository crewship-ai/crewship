package dockerutil

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/moby/moby/client"
)

// ReservedLabelPrefix starts every container label Crewship sets and reads
// back to decide what a container is (its crew, kind, installation, service,
// sandbox). The engine copies an image's labels onto every container created
// from it unless the create request sets the same key, so an image could
// otherwise make a container claim to be another crew's runtime.
const ReservedLabelPrefix = "crewship."

// managedByLabel marks containers Crewship created; backup reads it.
const managedByLabel = "managed-by"

// imageDeclaredLabels are reserved-namespace labels a crew's image may set on
// purpose; they say what the image wants, never who the container is.
var imageDeclaredLabels = map[string]bool{
	"crewship.backup.flush": true, // the crew's own pre-backup flush command
}

// reservedContainerLabels are the reserved keys the server reads on a
// container to decide what it is. They are set on every create, empty when
// the caller gives no value, even when the image cannot be inspected.
var reservedContainerLabels = []string{
	"crewship.crew-id", "crewship.crew", "crewship.kind", "crewship.instance-id",
	"crewship.svc", "crewship.temp", "crewship.sandbox-id", "crewship.sandbox-kind",
	"crewship.runtime-contract", "crewship.sidecar-hash", "crewship.agent-cli-sha256",
	"crewship.egress-fence-helper", "crewship.svc.spec_hash",
	"crewship.image.reference.instance-id", "crewship.image.reference.image-id",
	"crewship.image.reference.repo-digests", "crewship.image.reference.config-tags",
	managedByLabel,
	// crewship-mise-resolver- and crewship-provision- are container NAME
	// prefixes, not labels: the create request always sets the name, so an
	// image cannot supply it. crewship.svc.volume and crewship.svc.quota-*
	// label volumes, never containers.
}

// withoutImageReservedLabels returns create options whose labels override
// every reserved label the image could pass on: the keys in
// reservedContainerLabels, and any other crewship.* key (or managed-by) the
// image defines. A value the caller sets is kept. An explicitly empty value
// wins over the image's, because the engine merges labels by key. An image
// that cannot be inspected keeps the listed keys covered; only an engine that
// stayed silent through every attempt is an error, as the create request would
// wait for it all over again.
func withoutImageReservedLabels(ctx context.Context, cli containerCreator, opts client.ContainerCreateOptions) (client.ContainerCreateOptions, error) {
	if opts.Config == nil {
		return opts, nil
	}
	cfg := *opts.Config
	labels := maps.Clone(cfg.Labels)
	if labels == nil {
		labels = map[string]string{}
	}
	for _, k := range reservedContainerLabels {
		if _, ok := labels[k]; !ok {
			labels[k] = ""
		}
	}
	if inspector, ok := cli.(imageInspector); ok && cfg.Image != "" {
		img, err := inspector.ImageInspect(ctx, cfg.Image)
		if errors.Is(err, ErrEngineSilent) {
			return opts, fmt.Errorf("inspect the image of a new container: %w", err)
		}
		if err == nil && img.Config != nil {
			for k := range img.Config.Labels {
				if _, set := labels[k]; set || imageDeclaredLabels[k] {
					continue
				}
				if strings.HasPrefix(k, ReservedLabelPrefix) || k == managedByLabel {
					labels[k] = ""
				}
			}
		}
	}
	cfg.Labels = labels
	opts.Config = &cfg
	return opts, nil
}
