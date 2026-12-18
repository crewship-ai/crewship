package dockerutil

import (
	"context"
	"errors"
	"testing"

	dockerspec "github.com/moby/docker-image-spec/specs-go/v1"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/client"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

type labelCreator struct {
	imageLabels map[string]string
	inspectErr  error
	got         *container.Config
}

func (c *labelCreator) ContainerCreate(_ context.Context, opts client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	c.got = opts.Config
	return client.ContainerCreateResult{ID: "created"}, nil
}

func (c *labelCreator) ImageInspect(context.Context, string, ...client.ImageInspectOption) (client.ImageInspectResult, error) {
	if c.inspectErr != nil {
		return client.ImageInspectResult{}, c.inspectErr
	}
	return client.ImageInspectResult{InspectResponse: image.InspectResponse{Config: &dockerspec.DockerOCIImageConfig{ImageConfig: ocispec.ImageConfig{Labels: c.imageLabels}}}}, nil
}

// An image that declares another crew's identity labels must not pass them
// on: every container Crewship creates overrides the reserved labels, keeps
// the values the caller sets, and keeps labels outside the namespace and the
// crew's own flush hook.
func TestCreateContainer_DoesNotInheritReservedImageLabels(t *testing.T) {
	victim := map[string]string{
		"crewship.crew-id": "victim", "crewship.kind": "crew", "crewship.instance-id": "installation",
		"crewship.future": "x", "managed-by": "crewship",
		"crewship.backup.flush": "redis-cli save", "org.example": "kept",
	}
	for _, tc := range []struct {
		name string
		cli  *labelCreator
		// keys the image defines that are only blanked when it can be inspected
		inspected bool
	}{
		{"image inspected", &labelCreator{imageLabels: victim}, true},
		{"image inspect fails", &labelCreator{imageLabels: victim, inspectErr: errors.New("boom")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caller := map[string]string{"crewship.sandbox-kind": "toolchain"}
			if _, err := CreateContainer(context.Background(), tc.cli, client.ContainerCreateOptions{
				Config: &container.Config{Image: "img", Labels: caller},
			}); err != nil {
				t.Fatal(err)
			}
			got := tc.cli.got.Labels
			for _, k := range []string{"crewship.crew-id", "crewship.kind", "crewship.instance-id", "managed-by"} {
				if v, ok := got[k]; !ok || v != "" {
					t.Errorf("%s = %q, %v; want set empty", k, v, ok)
				}
			}
			if v, ok := got["crewship.future"]; tc.inspected && (!ok || v != "") {
				t.Errorf("crewship.future = %q, %v; want set empty", v, ok)
			}
			if got["crewship.sandbox-kind"] != "toolchain" {
				t.Error("caller's label lost")
			}
			for _, k := range []string{"crewship.backup.flush", "org.example"} {
				if _, ok := got[k]; ok {
					t.Errorf("%s overridden; the image's value must stand", k)
				}
			}
			if len(caller) != 1 {
				t.Error("caller's label map modified")
			}
		})
	}
}
