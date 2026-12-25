package api

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	dockerspec "github.com/moby/docker-image-spec/specs-go/v1"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/system"
	"github.com/moby/moby/client"

	dockerprovider "github.com/crewship-ai/crewship/internal/provider/docker"
	"github.com/crewship-ai/crewship/internal/resourcelifecycle"
)

// slowStartEngine answers slowly about the image of one crew and never
// finishes creating its reference container. Other images are quick.
type slowStartEngine struct {
	dockerprovider.ImageReferenceClient
	slow    string
	created map[string]client.ContainerInspectResult
}

func (e *slowStartEngine) ImageInspect(ctx context.Context, ref string, _ ...client.ImageInspectOption) (img client.ImageInspectResult, err error) {
	img.ID = "sha256:" + strings.Repeat("b", 64)
	if ref == e.slow {
		img.ID = e.slow
		select {
		case <-time.After(15 * time.Second):
		case <-ctx.Done():
			return img, ctx.Err()
		}
	}
	img.Config = &dockerspec.DockerOCIImageConfig{}
	return img, nil
}

func (e *slowStartEngine) ContainerInspect(_ context.Context, id string, _ client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	if c, ok := e.created[id]; ok {
		return c, nil
	}
	return client.ContainerInspectResult{}, cerrdefs.ErrNotFound
}

func (e *slowStartEngine) ContainerCreate(ctx context.Context, o client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	if o.Config.Image == e.slow {
		<-ctx.Done()
		// The engine is as slow to say that nothing was created.
		time.Sleep(15 * time.Second)
		return client.ContainerCreateResult{}, ctx.Err()
	}
	var c client.ContainerInspectResult
	c.Container.ID = strings.Repeat("c", 64)
	c.Container.Name, c.Container.Image, c.Container.Config = "/"+o.Name, o.Config.Image, o.Config
	c.Container.State = &container.State{Status: "created"}
	e.created[c.Container.ID] = c
	return client.ContainerCreateResult{ID: c.Container.ID}, nil
}

func (*slowStartEngine) ServerVersion(context.Context, client.ServerVersionOptions) (client.ServerVersionResult, error) {
	return client.ServerVersionResult{Components: []system.ComponentVersion{{Name: "Engine"}}}, nil
}

// A crew whose build just finished waits for the engine behind the slow start
// of another crew. The wait must not discard the build.
func TestFinishedBuildOutwaitsAnotherCrewsSlowStart(t *testing.T) {
	config := `{"image":"ubuntu:22.04"}`
	h, wsID, crewID := covProvRig(t, &covCommitClient{}, config)
	t.Cleanup(func() { resourcelifecycle.Images(h.db).SetReferenceProtector(nil) })
	synctest.Test(t, func(t *testing.T) {
		engine := &slowStartEngine{slow: "sha256:" + strings.Repeat("a", 64), created: map[string]client.ContainerInspectResult{}}
		resourcelifecycle.Images(h.db).SetReferenceProtector(dockerprovider.NewImageReferences(engine, strings.Repeat("d", 64)))
		started := time.Now()
		held := make(chan time.Duration, 1)
		go func() {
			_, _ = resourcelifecycle.Images(h.db).Preserve(t.Context(), []resourcelifecycle.ImageReference{{Ref: engine.slow, Required: true}})
			held <- time.Since(started)
		}()
		synctest.Wait() // the other crew has its turn
		if _, err := h.publishProvisionResult(crewID, wsID, provisionDefinition{Config: config}, revisionFixture()); err != nil {
			t.Errorf("the build was lost after %s: %v", time.Since(started), err)
		}
		if d := <-held; d <= 45*time.Second {
			t.Fatalf("the other crew took only %s; the test proves nothing", d)
		}
	})
	var selected string
	if err := h.db.QueryRow(`SELECT cached_image FROM crews WHERE id=?`, crewID).Scan(&selected); err != nil || selected != revisionFixture().CachedImage {
		t.Fatalf("selected %q, %v", selected, err)
	}
}
