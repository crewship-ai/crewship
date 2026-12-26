package docker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/dockerutil"
	"github.com/crewship-ai/crewship/internal/resourcelifecycle"
	dockerspec "github.com/moby/docker-image-spec/specs-go/v1"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/system"
	"github.com/moby/moby/client"
)

const referenceOwner = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
const referenceBorrower = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

type referenceFake struct {
	images     map[string]client.ImageInspectResult
	containers map[string]client.ContainerInspectResult
	creates    []client.ContainerCreateOptions
	removed    []string
	listErr    error
	createErr  error
	afterList  func()
}

func (*referenceFake) ServerVersion(context.Context, client.ServerVersionOptions) (client.ServerVersionResult, error) {
	return client.ServerVersionResult{Components: []system.ComponentVersion{{Name: "Engine"}}}, nil
}

func referenceFixture(t *testing.T) (*referenceFake, string) {
	t.Helper()
	id := "sha256:" + strings.Repeat("1", 64)
	var img client.ImageInspectResult
	// Reuse the SDK JSON shape without depending on its embedded OCI config.
	img.ID = id
	img.Config = newImageReferenceConfig(referenceOwner)
	img.Config.Volumes = map[string]struct{}{"/persisted": {}}
	return &referenceFake{images: map[string]client.ImageInspectResult{id: img}, containers: map[string]client.ContainerInspectResult{}}, id
}

func (f *referenceFake) ImageInspect(_ context.Context, ref string, _ ...client.ImageInspectOption) (client.ImageInspectResult, error) {
	img, ok := f.images[ref]
	if !ok {
		return img, cerrdefs.ErrNotFound
	}
	return img, nil
}

func (f *referenceFake) ContainerCreate(_ context.Context, o client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	if f.createErr != nil {
		return client.ContainerCreateResult{}, f.createErr
	}
	id := strings.Repeat("c", 64)
	if len(f.creates) > 0 {
		id = strings.Repeat("d", 64)
	}
	f.creates = append(f.creates, o)
	var c client.ContainerInspectResult
	c.Container.ID = id
	c.Container.Name = "/" + o.Name
	c.Container.HostConfig = o.HostConfig
	c.Container.Config = o.Config
	c.Container.Image = o.Config.Image
	c.Container.State = &container.State{Status: "created"}
	f.containers[id] = c
	return client.ContainerCreateResult{ID: id}, nil
}

func (f *referenceFake) ContainerInspect(_ context.Context, ref string, _ client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	for id, c := range f.containers {
		if ref == id || ref == strings.TrimPrefix(c.Container.Name, "/") {
			return c, nil
		}
	}
	return client.ContainerInspectResult{}, cerrdefs.ErrNotFound
}

func (f *referenceFake) ContainerList(_ context.Context, _ client.ContainerListOptions) (client.ContainerListResult, error) {
	if f.listErr != nil {
		return client.ContainerListResult{}, f.listErr
	}
	var out client.ContainerListResult
	for id := range f.containers {
		out.Items = append(out.Items, container.Summary{ID: id, Names: []string{f.containers[id].Container.Name}})
	}
	slices.SortFunc(out.Items, func(a, b container.Summary) int { return strings.Compare(a.ID, b.ID) })
	if f.afterList != nil {
		f.afterList()
	}
	return out, nil
}

func (f *referenceFake) ContainerRemove(_ context.Context, id string, o client.ContainerRemoveOptions) (client.ContainerRemoveResult, error) {
	if o.Force || o.RemoveVolumes {
		return client.ContainerRemoveResult{}, errors.New("unsafe container removal")
	}
	f.removed = append(f.removed, id)
	delete(f.containers, id)
	return client.ContainerRemoveResult{}, nil
}

func TestImageReferencesPreserveExactIDWithoutVolumesOrRuntimeOwnership(t *testing.T) {
	f, id := referenceFixture(t)
	p := NewImageReferences(f, referenceBorrower)
	refs := []resourcelifecycle.ImageReference{{Ref: id, Required: true}}
	for range 2 {
		resolved, err := p.Preserve(t.Context(), refs)
		if err != nil || resolved[id] != id {
			t.Fatalf("preserve: %v %v", resolved, err)
		}
	}
	if len(f.creates) != 1 {
		t.Fatalf("created %d reference containers", len(f.creates))
	}
	o := f.creates[0]
	if o.Config.Image != id || o.Config.Healthcheck.Test[0] != "NONE" || !o.Config.NetworkDisabled ||
		o.HostConfig.NetworkMode != "none" || !o.HostConfig.ReadonlyRootfs || o.HostConfig.Tmpfs["/persisted"] == "" ||
		o.Config.Labels[resourcelifecycle.InstanceLabel] != "" || o.Config.Labels["crewship.kind"] != "" ||
		o.Config.Labels[devcontainer.TempContainerLabelKey] != "" {
		t.Fatalf("unsafe reference container: %+v %+v", o.Config, o.HostConfig)
	}
	// A distinct installation must have its own daemon-visible reference.
	if _, err := NewImageReferences(f, referenceOwner).Preserve(t.Context(), refs); err != nil {
		t.Fatal(err)
	}
	if len(f.creates) != 2 || f.creates[0].Name == f.creates[1].Name {
		t.Fatal("installations shared a reference container")
	}
}

func TestImageReferencesMissingSelectedFailsButFutureOutputDoesNot(t *testing.T) {
	f, id := referenceFixture(t)
	delete(f.images, id)
	p := NewImageReferences(f, referenceBorrower)
	if _, err := p.Preserve(t.Context(), []resourcelifecycle.ImageReference{{Ref: id, Required: true}}); !errors.Is(err, cerrdefs.ErrNotFound) {
		t.Fatalf("missing selected environment must fail explicitly: %v", err)
	}
	if _, err := p.Preserve(t.Context(), []resourcelifecycle.ImageReference{{Ref: "crewship-cache:new-output", BuildInput: true}}); err != nil {
		t.Fatalf("future output prevented initial build: %v", err)
	}
	// Ordinary configuration can be saved without querying unavailable Docker.
	if _, err := NewImageReferences(nil, referenceBorrower).Preserve(t.Context(), []resourcelifecycle.ImageReference{{Ref: "ubuntu:24.04"}}); err != nil {
		t.Fatalf("public base save requires Docker: %v", err)
	}
}

func TestImageReferencesIfPresentKeepsAnExistingImageAndAcceptsAMissingOne(t *testing.T) {
	f, id := referenceFixture(t)
	p := NewImageReferences(f, referenceBorrower)
	resolved, err := p.Preserve(t.Context(), []resourcelifecycle.ImageReference{{Ref: id, IfPresent: true}})
	if err != nil || resolved[id] != id {
		t.Fatalf("present deleted-crew environment was not kept: %v %v", resolved, err)
	}
	missing := "sha256:" + strings.Repeat("9", 64)
	for _, ref := range []resourcelifecycle.ImageReference{
		{Ref: missing, IfPresent: true},
		{Ref: missing, IfPresent: true, BuildInput: true},
		{Ref: "crewship-cache:reclaimed", IfPresent: true},
	} {
		if _, err := p.Preserve(t.Context(), []resourcelifecycle.ImageReference{ref}); err != nil {
			t.Fatalf("missing deleted-crew environment %+v refused: %v", ref, err)
		}
	}
	// Required wins: a live crew's missing environment still fails.
	if _, err := p.Preserve(t.Context(), []resourcelifecycle.ImageReference{{Ref: missing, Required: true, IfPresent: true}}); !errors.Is(err, cerrdefs.ErrNotFound) {
		t.Fatalf("required environment admitted while missing: %v", err)
	}
	if _, err := p.Preserve(t.Context(), []resourcelifecycle.ImageReference{{Ref: missing, BuildInput: true}}); err == nil {
		t.Fatal("missing local build input without if-present must still fail")
	}
}

func TestImageReferencesCreationRaceAndForeignNameCollisionFailClosed(t *testing.T) {
	f, id := referenceFixture(t)
	f.createErr = cerrdefs.ErrNotFound // owner deleted between inspect/create
	if _, err := NewImageReferences(f, referenceBorrower).Preserve(t.Context(), []resourcelifecycle.ImageReference{{Ref: id, Required: true}}); err == nil {
		t.Fatal("lost create race was accepted")
	}
	f.createErr = nil
	var collision client.ContainerInspectResult
	collision.Container.Name = "/" + imageReferenceName(referenceBorrower, id)
	f.containers["foreign"] = collision
	if _, err := NewImageReferences(f, referenceBorrower).Preserve(t.Context(), []resourcelifecycle.ImageReference{{Ref: id, Required: true}}); err == nil {
		t.Fatal("foreign deterministic name collision was adopted")
	}
	if len(f.removed) != 0 || len(f.creates) != 0 {
		t.Fatal("conflicting resources were mutated")
	}
}

func TestImageReferencesStrictAdmissionRechecksDisappearedDaemonEvidence(t *testing.T) {
	for _, missing := range []string{"pin", "image"} {
		t.Run(missing, func(t *testing.T) {
			f, id := referenceFixture(t)
			p := NewImageReferences(f, referenceBorrower)
			refs := []resourcelifecycle.ImageReference{{Ref: id, Required: true}}
			if _, err := p.Preserve(t.Context(), refs); err != nil {
				t.Fatal(err)
			}
			f.containers = map[string]client.ContainerInspectResult{}
			if missing == "image" {
				delete(f.images, id)
			}
			_, err := p.Preserve(t.Context(), refs)
			if missing == "image" {
				if !errors.Is(err, cerrdefs.ErrNotFound) {
					t.Fatalf("cached knowledge hid missing selected image: %v", err)
				}
			} else if err != nil || len(f.creates) != 2 {
				t.Fatalf("missing pin was not repaired: creates=%d error=%v", len(f.creates), err)
			}
		})
	}
}

func TestImageReferencesRejectMutableCrossInstallationBuildInput(t *testing.T) {
	f, id := referenceFixture(t)
	alias := "crewship-cache:" + referenceOwner + "-111111111111"
	f.images[alias] = f.images[id]
	p := NewImageReferences(f, referenceBorrower)
	if _, err := p.Preserve(t.Context(), []resourcelifecycle.ImageReference{{Ref: alias, BuildInput: true}}); err == nil {
		t.Fatal("build accepted a foreign mutable alias after pinning another ID")
	}
	resolved, err := p.Preserve(t.Context(), []resourcelifecycle.ImageReference{{Ref: alias, Required: true}})
	if err != nil || resolved[alias] != id {
		t.Fatalf("runtime did not receive exact pinned ID: %v %v", resolved, err)
	}
}

func TestImageReferencesReconcileDeferScope(t *testing.T) {
	for _, mode := range []string{"missing image", "running container", "selected running container", "active build", "incomplete inventory", "selection recheck fails"} {
		t.Run(mode, func(t *testing.T) {
			f, first := referenceFixture(t)
			second := "sha256:" + strings.Repeat("2", 64)
			img := f.images[first]
			img.ID = second
			f.images[second] = img
			p := NewImageReferences(f, referenceBorrower)
			if _, err := p.Preserve(t.Context(), []resourcelifecycle.ImageReference{{Ref: first, Required: true}, {Ref: second, Required: true}}); err != nil {
				t.Fatal(err)
			}
			firstContainer := strings.Repeat("c", 64)
			secondContainer := strings.Repeat("d", 64)
			gate := &resourcelifecycle.ImageUse{}
			reads := 0
			switch mode {
			case "missing image":
				delete(f.images, first)
			case "running container", "selected running container":
				f.containers[firstContainer].Container.State.Running = true
				f.containers[firstContainer].Container.State.Status = "running"
			case "active build":
				release, err := gate.UseImages(t.Context(), first)
				if err != nil {
					t.Fatal(err)
				}
				defer release()
			case "incomplete inventory":
				f.listErr = errors.New("incomplete list")
			}
			err := p.Reconcile(t.Context(), gate, func(context.Context) ([]resourcelifecycle.ImageReference, error) {
				reads++
				if mode == "selected running container" {
					return []resourcelifecycle.ImageReference{{Ref: first}}, nil
				}
				if mode == "selection recheck fails" && reads == 2 {
					return nil, errors.New("incomplete selection")
				}
				return nil, nil
			})
			var partial *ReferenceSweepError
			switch mode {
			case "incomplete inventory", "selection recheck fails":
				if err == nil || len(f.removed) != 0 {
					t.Fatalf("global failure: removed=%v err=%v", f.removed, err)
				}
				if mode == "selection recheck fails" && (!errors.As(err, &partial) || partial.Deferred != 2 || reads != 2) {
					t.Fatalf("failed recheck: reads=%d err=%v", reads, err)
				}
				return
			case "missing image":
				if err != nil || !slices.Equal(f.removed, []string{firstContainer, secondContainer}) {
					t.Fatalf("removed=%v err=%v", f.removed, err)
				}
				return
			case "running container", "selected running container":
				if !errors.As(err, &partial) || partial.Deferred != 1 {
					t.Fatalf("expected one deferred reference: %v", err)
				}
			case "active build":
				if err != nil {
					t.Fatal(err)
				}
			}
			if !slices.Equal(f.removed, []string{secondContainer}) {
				t.Fatalf("removed %v", f.removed)
			}
		})
	}
}

func TestImageReferencesReconcileChecksFreshSelectionAndAcquisition(t *testing.T) {
	for _, mode := range []string{"late selection", "active build", "unreferenced", "inventory failure", "database failure"} {
		t.Run(mode, func(t *testing.T) {
			f, id := referenceFixture(t)
			p := NewImageReferences(f, referenceBorrower)
			if _, err := p.Preserve(t.Context(), []resourcelifecycle.ImageReference{{Ref: id, Required: true}}); err != nil {
				t.Fatal(err)
			}
			gate := &resourcelifecycle.ImageUse{}
			var desired []resourcelifecycle.ImageReference
			if mode == "late selection" {
				f.afterList = func() { desired = []resourcelifecycle.ImageReference{{Ref: id, Required: true}} }
			}
			if mode == "active build" {
				release, err := gate.UseImages(t.Context(), id)
				if err != nil {
					t.Fatal(err)
				}
				defer release()
			}
			if mode == "inventory failure" {
				f.listErr = errors.New("Docker unavailable")
			}
			err := p.Reconcile(t.Context(), gate, func(context.Context) ([]resourcelifecycle.ImageReference, error) {
				if mode == "database failure" {
					return nil, errors.New("database unavailable")
				}
				return desired, nil
			})
			if (mode == "inventory failure" || mode == "database failure") && err == nil {
				t.Fatal("incomplete evidence was accepted")
			}
			want := 0
			if mode == "unreferenced" {
				want = 1
			}
			if len(f.removed) != want {
				t.Fatalf("removed %d references, want %d: %v", len(f.removed), want, err)
			}
		})
	}
}

// Reference config shape is intentionally shared with real ImageInspect JSON.
func newImageReferenceConfig(owner string) *dockerspec.DockerOCIImageConfig {
	c := &dockerspec.DockerOCIImageConfig{}
	c.Labels = map[string]string{devcontainer.ImageInstanceLabel: owner, devcontainer.ImageKindLabel: devcontainer.ImageKindCrew}
	return c
}

func TestImageReferencesRetainUnlabelledLegacySelectionsWithoutClaimingOwnership(t *testing.T) {
	f, id := referenceFixture(t)
	img := f.images[id]
	img.Config.Labels = nil
	f.images[id] = img
	if _, err := NewImageReferences(f, referenceBorrower).Preserve(t.Context(), []resourcelifecycle.ImageReference{{Ref: id, Required: true}}); err != nil {
		t.Fatal(err)
	}
	if len(f.creates) != 1 || f.creates[0].Config.Image != id {
		t.Fatal("legacy exact selection was left invisible to non-force deletion")
	}
	if len(f.images[id].Config.Labels) != 0 {
		t.Fatal("reference changed source image provenance")
	}
}

type podmanReferenceFake struct{ *referenceFake }

func (*podmanReferenceFake) ServerVersion(context.Context, client.ServerVersionOptions) (client.ServerVersionResult, error) {
	return client.ServerVersionResult{Components: []system.ComponentVersion{{Name: "Podman Engine"}}}, nil
}
func TestPodmanReferenceWithDisplayTag(t *testing.T) {
	f, id := referenceFixture(t)
	tag := "localhost/crewship-cache:sample"
	img := f.images[id]
	img.RepoTags = []string{tag}
	f.images[id] = img
	refs := []resourcelifecycle.ImageReference{{Ref: id, Required: true}}
	p := NewImageReferences(&podmanReferenceFake{f}, referenceBorrower)
	if _, err := p.Preserve(t.Context(), refs); err != nil {
		t.Fatal(err)
	}
	for key, ref := range f.containers {
		ref.Container.Image = strings.TrimPrefix(id, "sha256:")
		ref.Container.Config.Image = tag
		f.containers[key] = ref
	}
	if _, err := p.Preserve(t.Context(), refs); err != nil {
		t.Fatalf("verified image with Podman display tag: %v", err)
	}
	img.RepoTags = nil
	f.images[id] = img
	if _, err := p.Preserve(t.Context(), refs); err != nil {
		t.Fatalf("retag broke the retained revision: %v", err)
	}
	gate := &resourcelifecycle.ImageUse{}
	if err := p.Reconcile(t.Context(), gate, func(context.Context) ([]resourcelifecycle.ImageReference, error) { return refs, nil }); err != nil || len(f.removed) != 0 {
		t.Fatalf("reconcile retained revision: %v", err)
	}
	if _, err := NewImageReferences(f, referenceBorrower).Preserve(t.Context(), refs); err == nil {
		t.Fatal("accepted display tag without Podman evidence")
	}
	for key, ref := range f.containers {
		ref.Container.Image = strings.Repeat("b", 64)
		f.containers[key] = ref
	}
	if _, err := p.Preserve(t.Context(), refs); err == nil {
		t.Fatal("display tag overrode immutable image mismatch")
	}
}

// Reproduce the compat engine returning a display name on the first
// post-create inspect. Only the version probe before create can complete.
type slowReferencePodman struct {
	*referenceFake
	initialErr error
	probes     int
	display    string
}

func (f *slowReferencePodman) ServerVersion(context.Context, client.ServerVersionOptions) (client.ServerVersionResult, error) {
	f.probes++
	if f.initialErr != nil {
		return client.ServerVersionResult{}, f.initialErr
	}
	if f.probes > 1 {
		return client.ServerVersionResult{}, context.DeadlineExceeded
	}
	return client.ServerVersionResult{Components: []system.ComponentVersion{{Name: "Podman Engine"}}}, nil
}

func (f *slowReferencePodman) ContainerInspect(ctx context.Context, id string, opts client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	c, err := f.referenceFake.ContainerInspect(ctx, id, opts)
	if err == nil {
		cfg := *c.Container.Config
		cfg.Image = f.display
		c.Container.Config = &cfg
	}
	return c, err
}

func TestPodmanReferenceConfirmationAfterSlowCreate(t *testing.T) {
	f, id := referenceFixture(t)
	const display = "docker.io/library/crewship-cache:synthetic"
	img := f.images[id]
	img.RepoTags = []string{display}
	f.images[id] = img
	daemon := &slowReferencePodman{referenceFake: f, display: display}
	p := NewImageReferences(daemon, referenceBorrower)
	result, err := p.Preserve(t.Context(), []resourcelifecycle.ImageReference{{Ref: id, Required: true}})
	if err != nil || result[id] != id || daemon.probes != 1 || len(f.creates) != 1 {
		t.Fatalf("confirmation: %v probes=%d creates=%d: %v", result, daemon.probes, len(f.creates), err)
	}
}

func TestPodmanReferenceInitialProbeFailureLeavesNoContainer(t *testing.T) {
	f, id := referenceFixture(t)
	const tag = "docker.io/library/crewship-cache:probe-retry"
	img := f.images[id]
	img.RepoTags = []string{tag}
	f.images[id] = img
	offline := errors.New("version service unavailable")
	daemon := &slowReferencePodman{referenceFake: f, display: tag, initialErr: offline}
	p := NewImageReferences(daemon, referenceBorrower)
	refs := []resourcelifecycle.ImageReference{{Ref: id, Required: true}}
	if _, err := p.Preserve(t.Context(), refs); !errors.Is(err, offline) || len(f.creates) != 0 {
		t.Fatalf("initial probe: creates=%d err=%v", len(f.creates), err)
	}
	daemon.initialErr = nil
	daemon.probes = 0
	if _, err := p.Preserve(t.Context(), refs); err != nil || len(f.creates) != 1 || f.creates[0].Config.Labels[imageReferenceTagsLabel] != tag {
		t.Fatalf("retry: creates=%d err=%v", len(f.creates), err)
	}
}

// A missing image record can outlive its cache tag and leave a created
// reference behind. The reference may be released after validating the pin.
func TestUnselectedReferenceWithMissingImageEventuallyReleased(t *testing.T) {
	f, id := referenceFixture(t)
	refs := NewImageReferences(f, referenceBorrower)
	if _, err := refs.Preserve(t.Context(), []resourcelifecycle.ImageReference{{Ref: id, Required: true}}); err != nil {
		t.Fatal(err)
	}
	delete(f.images, id)
	empty := func(context.Context) ([]resourcelifecycle.ImageReference, error) { return nil, nil }
	gate := &resourcelifecycle.ImageUse{}
	var err error
	for range 2 {
		err = refs.Reconcile(t.Context(), gate, empty)
	}
	if err != nil || len(f.containers) != 0 {
		t.Fatalf("after two complete inventories: retained=%d err=%v", len(f.containers), err)
	}
}

type referenceInspectError struct {
	*referenceFake
	failRef string
}

func (f referenceInspectError) ImageInspect(ctx context.Context, ref string, opts ...client.ImageInspectOption) (client.ImageInspectResult, error) {
	if ref == f.failRef {
		return client.ImageInspectResult{}, errors.New("engine unavailable")
	}
	return f.referenceFake.ImageInspect(ctx, ref, opts...)
}

func TestMissingImageReferenceRequiresCompleteEvidence(t *testing.T) {
	for _, mode := range []string{"selected id", "selected alias", "unresolved alias", "selected after inventory", "lease on unknown alias", "provider error", "foreign owner", "different image label", "running", "data volume", "host bind", "writable container", "application command", "wrong name", "db error"} {
		t.Run(mode, func(t *testing.T) {
			f, id := referenceFixture(t)
			p := NewImageReferences(f, referenceBorrower)
			if _, err := p.Preserve(t.Context(), []resourcelifecycle.ImageReference{{Ref: id, Required: true}}); err != nil {
				t.Fatal(err)
			}
			cid := strings.Repeat("c", 64)
			c := f.containers[cid]
			alias := "crewship-cache:" + referenceOwner + "-111111111111"
			gate := &resourcelifecycle.ImageUse{}
			var wanted []resourcelifecycle.ImageReference
			delete(f.images, id)
			switch mode {
			case "selected id":
				wanted = []resourcelifecycle.ImageReference{{Ref: id}}
			case "selected alias":
				c.Container.Config.Labels[imageReferenceTagsLabel] = alias
				wanted = []resourcelifecycle.ImageReference{{Ref: "docker.io/library/" + alias}}
			case "unresolved alias":
				wanted = []resourcelifecycle.ImageReference{{Ref: "registry.example/private:old"}}
			case "lease on unknown alias":
				release, err := gate.UseImages(t.Context(), "unrecorded:alias")
				if err != nil {
					t.Fatal(err)
				}
				defer release()
			case "provider error":
				p.client = referenceInspectError{f, id}
			case "foreign owner":
				c.Container.Config.Labels[imageReferenceOwnerLabel] = referenceOwner
			case "different image label":
				c.Container.Config.Labels[imageReferenceIDLabel] = "sha256:" + strings.Repeat("5", 64)
			case "running":
				c.Container.State.Running = true
			case "data volume":
				c.Container.Mounts = []container.MountPoint{{Type: "volume", Name: "customer-data"}}
			case "host bind":
				c.Container.HostConfig.Binds = []string{"/srv/customer:/data"}
			case "writable container":
				c.Container.HostConfig.ReadonlyRootfs = false
			case "application command":
				c.Container.Config.Cmd = []string{"start-application"}
			case "wrong name":
				c.Container.Name = "/crewship-image-ref-other"
			}
			f.containers[cid] = c
			reads := 0
			err := p.Reconcile(t.Context(), gate, func(context.Context) ([]resourcelifecycle.ImageReference, error) {
				reads++
				if mode == "db error" && reads == 2 {
					return nil, errors.New("read failed")
				}
				if mode == "selected after inventory" && reads == 2 {
					return []resourcelifecycle.ImageReference{{Ref: id}}, nil
				}
				return wanted, nil
			})
			if len(f.containers) != 1 || len(f.removed) != 0 {
				t.Fatalf("removed=%v err=%v", f.removed, err)
			}
		})
	}
}

func TestImageReferenceRegistryDigestProtectsDistinctConfigID(t *testing.T) {
	for _, mode := range []string{"selection", "acquisition", "missing image", "legacy missing image"} {
		t.Run(mode, func(t *testing.T) {
			f, id := referenceFixture(t)
			img := f.images[id]
			ref := "registry.example/team/work@sha256:" + strings.Repeat("9", 64)
			img.RepoDigests = []string{ref}
			f.images[id] = img
			pins := NewImageReferences(f, referenceBorrower)
			if _, err := pins.Preserve(t.Context(), []resourcelifecycle.ImageReference{{Ref: id, Required: true}}); err != nil {
				t.Fatal(err)
			}
			required := []resourcelifecycle.ImageReference{{Ref: ref}}
			gate := &resourcelifecycle.ImageUse{}
			switch mode {
			case "acquisition":
				required = nil
				release, err := gate.UseImages(t.Context(), ref)
				if err != nil {
					t.Fatal(err)
				}
				defer release()
			case "missing image", "legacy missing image":
				delete(f.images, id)
				if mode == "legacy missing image" {
					for _, c := range f.containers {
						delete(c.Container.Config.Labels, imageReferenceDigestsLabel)
					}
				}
			}
			err := pins.Reconcile(t.Context(), gate, func(context.Context) ([]resourcelifecycle.ImageReference, error) { return required, nil })
			if len(f.containers) != 1 || len(f.removed) != 0 {
				t.Fatalf("lost registry selection: removed=%v err=%v", f.removed, err)
			}
			if mode == "legacy missing image" {
				var partial *ReferenceSweepError
				if !errors.As(err, &partial) || partial.Deferred != 1 {
					t.Fatalf("want unresolved legacy selection: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}

// The dormant feature has lost its catalog entry. A cache miss for an
// optional external base is a different observation from a failed inspect.
func TestMissingFeaturePinWithColdConfiguredBase(t *testing.T) {
	const base = "mcr.microsoft.com/devcontainers/javascript-node:26-trixie"
	modes := []string{"base not pulled", "base selects missing feature", "base selects another image", "engine failure", "unknown origin", "required reference", "active build input", "managed feature", "managed cache", "operator snapshot", "private base", "similar MCR repository", "similar MCR registry", "uncataloged tag", "service only", "absent digest", "recorded alias", "no feature provenance", "unparseable tag"}
	for _, base := range devcontainer.BuiltinBaseImages() {
		modes = append(modes, base.Image)
	}
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
			f, id := referenceFixture(t)
			pins := NewImageReferences(f, referenceBorrower)
			if _, err := pins.Preserve(t.Context(), []resourcelifecycle.ImageReference{{Ref: id, Required: true}}); err != nil {
				t.Fatal(err)
			}
			containerID := strings.Repeat("c", 64)
			labels := f.containers[containerID].Container.Config.Labels
			// Docker retains the source image labels that weren't overridden
			// when the reference container was created.
			labels[devcontainer.ImageInstanceLabel] = referenceOwner
			labels[devcontainer.ImageKindLabel] = devcontainer.ImageKindFeature
			labels[devcontainer.ImageAcquisitionKeyLabel] = strings.Repeat("a", 64)
			img := f.images[id]
			delete(f.images, id)
			ref := resourcelifecycle.ImageReference{Ref: base, ConfiguredBaseOnly: true}
			catalogBase := strings.HasPrefix(mode, "mcr.microsoft.com/")
			if catalogBase {
				ref.Ref = mode
			}
			switch mode {
			case "base selects missing feature":
				f.images[base] = img
			case "base selects another image":
				img.ID = "sha256:" + strings.Repeat("3", 64)
				f.images[base] = img
			case "engine failure":
				pins.client = referenceInspectError{f, base}
			case "active build input":
				ref.BuildInput = true
			case "unknown origin", "service only":
				ref.ConfiguredBaseOnly = false
			case "required reference":
				ref.Required = true
			case "managed feature":
				ref.Ref = "docker.io/library/crewship-feat:other"
			case "uncataloged tag":
				ref.Ref = "mcr.microsoft.com/devcontainers/javascript-node:custom"
			case "managed cache":
				ref.Ref = "crewship-cache:other"
			case "operator snapshot":
				ref.Ref = "docker.io/crewship-env/ops:snapshot"
			case "private base":
				ref.Ref = "registry.example/private/base:dev"
			case "similar MCR repository":
				ref.Ref = "mcr.microsoft.com/devcontainers/javascript-node-local:22-bookworm"
			case "similar MCR registry":
				ref.Ref = "mcr.microsoft.com.example/devcontainers/javascript-node:22-bookworm"
			case "absent digest":
				ref.Ref = "registry.example/feature@sha256:" + strings.Repeat("3", 64)
			case "recorded alias":
				labels[imageReferenceTagsLabel] = base
			case "no feature provenance":
				delete(labels, devcontainer.ImageAcquisitionKeyLabel)
			case "unparseable tag":
				ref.Ref = "example.test/app:bad tag"
			}
			err := pins.Reconcile(t.Context(), &resourcelifecycle.ImageUse{}, func(context.Context) ([]resourcelifecycle.ImageReference, error) {
				return []resourcelifecycle.ImageReference{ref}, nil
			})
			wantRelease := catalogBase || mode == "base not pulled" || mode == "base selects another image"
			if (len(f.removed) == 1) != wantRelease || wantRelease && err != nil {
				t.Fatalf("removed=%v err=%v", f.removed, err)
			}
		})
	}
}

// deadlineRecordingFake records how long each reference create may take.
type deadlineRecordingFake struct {
	*referenceFake
	budgets []time.Duration
}

func (f *deadlineRecordingFake) ContainerCreate(ctx context.Context, o client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	if deadline, ok := ctx.Deadline(); ok {
		f.budgets = append(f.budgets, time.Until(deadline))
	} else {
		f.budgets = append(f.budgets, -1)
	}
	return f.referenceFake.ContainerCreate(ctx, o)
}

// A rebuild while an agent runs keeps the engine busy committing and cleaning a
// large scratch container. Retaining the new image must wait for the engine for
// longer than a few seconds, while still honouring a shorter caller deadline.
func TestImageReferenceCreateWaitsForBusyEngine(t *testing.T) {
	f, id := referenceFixture(t)
	daemon := &deadlineRecordingFake{referenceFake: f}
	refs := []resourcelifecycle.ImageReference{{Ref: id, Required: true}}
	if _, err := NewImageReferences(daemon, referenceBorrower).Preserve(t.Context(), refs); err != nil {
		t.Fatal(err)
	}
	if len(daemon.budgets) != 1 || daemon.budgets[0] < 25*time.Second || daemon.budgets[0] > imageReferenceStepTimeout {
		t.Fatalf("create budget %v, want about %v", daemon.budgets, imageReferenceStepTimeout)
	}

	f2, id2 := referenceFixture(t)
	daemon = &deadlineRecordingFake{referenceFake: f2}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if _, err := NewImageReferences(daemon, referenceBorrower).Preserve(ctx, []resourcelifecycle.ImageReference{{Ref: id2, Required: true}}); err != nil {
		t.Fatal(err)
	}
	if len(daemon.budgets) != 1 || daemon.budgets[0] > 2*time.Second {
		t.Fatalf("create budget %v ignored the caller's 2s deadline", daemon.budgets)
	}
}

// A retention waiting behind another must give up when its caller's deadline
// passes instead of consuming the whole budget of a concurrent publish.
func TestImageReferencePreserveStopsWaitingAtCallerDeadline(t *testing.T) {
	f, id := referenceFixture(t)
	p := NewImageReferences(f, referenceBorrower)
	if !p.tryLock() {
		t.Fatal("fresh protection was busy")
	}
	defer p.unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err := p.Preserve(ctx, []resourcelifecycle.ImageReference{{Ref: id, Required: true}})
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(started) > 5*time.Second || len(f.creates) != 0 {
		t.Fatalf("held protection returned %v after %v with %d creates", err, time.Since(started), len(f.creates))
	}
}

// References that need no engine work must not wait for other retentions.
func TestImageReferencePreserveSkipsNoOpReferencesWithoutLock(t *testing.T) {
	f, _ := referenceFixture(t)
	p := NewImageReferences(f, referenceBorrower)
	if !p.tryLock() {
		t.Fatal("fresh protection was busy")
	}
	defer p.unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	resolved, err := p.Preserve(ctx, []resourcelifecycle.ImageReference{{}, {Ref: "docker.io/library/ubuntu:24.04"}})
	if err != nil || len(resolved) != 0 {
		t.Fatalf("no-op references returned %v, %v", resolved, err)
	}
}

// slowFake leaves the first questions of each kind unanswered.
type slowFake struct {
	*referenceFake
	silent, images, containers, versions int
}

func (f *slowFake) answer(ctx context.Context, asked *int) error {
	*asked++
	if *asked > f.silent {
		return nil
	}
	<-ctx.Done()
	return ctx.Err()
}

func (f *slowFake) ImageInspect(ctx context.Context, ref string, o ...client.ImageInspectOption) (client.ImageInspectResult, error) {
	if err := f.answer(ctx, &f.images); err != nil {
		return client.ImageInspectResult{}, err
	}
	return f.referenceFake.ImageInspect(ctx, ref, o...)
}

func (f *slowFake) ContainerInspect(ctx context.Context, id string, o client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	if err := f.answer(ctx, &f.containers); err != nil {
		return client.ContainerInspectResult{}, err
	}
	return f.referenceFake.ContainerInspect(ctx, id, o)
}

func (f *slowFake) ServerVersion(ctx context.Context, o client.ServerVersionOptions) (client.ServerVersionResult, error) {
	if err := f.answer(ctx, &f.versions); err != nil {
		return client.ServerVersionResult{}, err
	}
	return f.referenceFake.ServerVersion(ctx, o)
}

// An engine that is slow to answer a query is asked again, as everywhere else
// a start depends on it; the reference container is still created once.
func TestImageReferenceQueriesAreRepeated(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, id := referenceFixture(t)
		slow := &slowFake{referenceFake: f, silent: 1}
		got, err := NewImageReferences(slow, referenceBorrower).Preserve(t.Context(), []resourcelifecycle.ImageReference{{Ref: id, Required: true}})
		if err != nil || got[id] != id || len(f.creates) != 1 {
			t.Fatalf("resolved %v, %d containers created, err=%v", got, len(f.creates), err)
		}
	})
	synctest.Test(t, func(t *testing.T) {
		f, id := referenceFixture(t)
		slow := &slowFake{referenceFake: f, silent: 99}
		_, err := NewImageReferences(slow, referenceBorrower).Preserve(t.Context(), []resourcelifecycle.ImageReference{{Ref: id, Required: true}})
		if !errors.Is(err, dockerutil.ErrEngineSilent) || slow.images != 3 || len(f.creates) != 0 {
			t.Fatalf("%d questions, %d containers created, err=%v", slow.images, len(f.creates), err)
		}
	})
}

// gateFake answers every question about any image but quick only when it is
// asked for the third time.
type gateFake struct {
	*referenceFake
	quick string
	asked map[string]int
}

func (f *gateFake) answer(ctx context.Context, what string) error {
	f.asked[what]++
	if what == f.quick || what == imageReferenceName(referenceBorrower, f.quick) || f.asked[what]%3 == 0 {
		return nil
	}
	<-ctx.Done()
	return ctx.Err()
}

func (f *gateFake) ImageInspect(ctx context.Context, ref string, o ...client.ImageInspectOption) (client.ImageInspectResult, error) {
	if err := f.answer(ctx, ref); err != nil {
		return client.ImageInspectResult{}, err
	}
	return f.referenceFake.ImageInspect(ctx, ref, o...)
}

func (f *gateFake) ContainerInspect(ctx context.Context, id string, o client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	if err := f.answer(ctx, id); err != nil {
		return client.ContainerInspectResult{}, err
	}
	return f.referenceFake.ContainerInspect(ctx, id, o)
}

// One crew on a slow engine holds the gate for a bounded time, however many
// images it secures: the next crew does not wait for all their attempts.
func TestImageReferenceGateIsHeldForABoundedTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, id := referenceFixture(t)
		var slow []resourcelifecycle.ImageReference
		for _, digit := range []string{"2", "3", "4"} {
			img := f.images[id]
			img.ID = "sha256:" + strings.Repeat(digit, 64)
			f.images[img.ID] = img
			slow = append(slow, resourcelifecycle.ImageReference{Ref: img.ID, Required: true})
		}
		// The quick crew's reference exists already.
		if _, err := NewImageReferences(f, referenceBorrower).Preserve(t.Context(), []resourcelifecycle.ImageReference{{Ref: id, Required: true}}); err != nil {
			t.Fatal(err)
		}
		p := NewImageReferences(&gateFake{referenceFake: f, quick: id, asked: map[string]int{}}, referenceBorrower)
		first := make(chan error, 1)
		go func() {
			_, err := p.Preserve(t.Context(), slow)
			first <- err
		}()
		synctest.Wait() // the first crew holds the gate
		started := time.Now()
		got, err := p.Preserve(t.Context(), []resourcelifecycle.ImageReference{{Ref: id, Required: true}})
		waited := time.Since(started)
		if err != nil || got[id] != id || waited > 95*time.Second {
			t.Fatalf("the second crew waited %s: %v, err=%v", waited, got, err)
		}
		if err := <-first; !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("the first crew: %v", err)
		}
	})
}

// lateFake creates the container only after the caller stopped waiting.
type lateFake struct {
	*referenceFake
	sent   int
	finish func()
}

func (f *lateFake) ContainerCreate(ctx context.Context, o client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	f.sent++
	<-ctx.Done()
	f.finish = func() { _, _ = f.referenceFake.ContainerCreate(context.Background(), o) }
	return client.ContainerCreateResult{}, ctx.Err()
}

func TestImageReferenceCreatedLateIsAdopted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, id := referenceFixture(t)
		late := &lateFake{referenceFake: f}
		p := NewImageReferences(late, referenceBorrower)
		refs := []resourcelifecycle.ImageReference{{Ref: id, Required: true}}
		if _, err := p.Preserve(t.Context(), refs); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("first request: %v", err)
		}
		late.finish()
		got, err := p.Preserve(t.Context(), refs)
		if err != nil || got[id] != id || late.sent != 1 || len(f.containers) != 1 {
			t.Fatalf("resolved %v, creation sent %d times, %d containers, err=%v", got, late.sent, len(f.containers), err)
		}
	})
}

// steadyFake answers everything, only slowly.
type steadyFake struct {
	*referenceFake
	create time.Duration
}

func (f *steadyFake) ContainerCreate(ctx context.Context, o client.ContainerCreateOptions) (client.ContainerCreateResult, error) {
	select {
	case <-time.After(f.create):
		return f.referenceFake.ContainerCreate(ctx, o)
	case <-ctx.Done():
		return client.ContainerCreateResult{}, ctx.Err()
	}
}

func severalReferences(f *referenceFake, id string, n int) (refs []resourcelifecycle.ImageReference) {
	for i := range n {
		img := f.images[id]
		img.ID = fmt.Sprintf("sha256:%064x", i+1)
		f.images[img.ID] = img
		refs = append(refs, resourcelifecycle.ImageReference{Ref: img.ID, Required: true})
	}
	return refs
}

// A restore secures the images of all its crews in one call. Each has its own
// limit, and a crew that starts meanwhile waits for one image, not for all.
func TestImageReferenceLimitIsPerImage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, id := referenceFixture(t)
		refs := severalReferences(f, id, 12)
		p := NewImageReferences(&steadyFake{referenceFake: f, create: 10 * time.Second}, referenceBorrower)
		restored := make(chan error, 1)
		go func() {
			got, err := p.Preserve(t.Context(), refs)
			if err == nil && len(got) != len(refs) {
				err = fmt.Errorf("%d of %d images resolved", len(got), len(refs))
			}
			restored <- err
		}()
		synctest.Wait() // the restore holds the gate
		started := time.Now()
		if _, err := p.Preserve(t.Context(), []resourcelifecycle.ImageReference{{Ref: id, Required: true}}); err != nil {
			t.Fatalf("the starting crew: %v", err)
		}
		if waited := time.Since(started); waited > 20*time.Second {
			t.Errorf("the starting crew took %s", waited)
		}
		if err := <-restored; err != nil {
			t.Fatalf("the restore: %v", err)
		}
	})
}

// A cancelled caller stops between two images as well as within one.
func TestImageReferencePreserveStopsWhenCancelled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, id := referenceFixture(t)
		ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
		defer cancel()
		_, err := NewImageReferences(&steadyFake{referenceFake: f, create: 10 * time.Second}, referenceBorrower).Preserve(ctx, severalReferences(f, id, 12))
		if !errors.Is(err, context.DeadlineExceeded) || len(f.creates) != 2 {
			t.Fatalf("%d containers created, err=%v", len(f.creates), err)
		}
	})
}

// While the gate is free between two images nothing selects the first one yet.
// What the caller holds keeps its reference from being released.
func TestImageReferenceIsKeptBetweenTwoImages(t *testing.T) {
	unselected := func(context.Context) ([]resourcelifecycle.ImageReference, error) { return nil, nil }
	for name, hold := range map[string]func(*resourcelifecycle.ImageUse, string) (func(), error){
		"start, edit":  func(g *resourcelifecycle.ImageUse, _ string) (func(), error) { return g.Use(), nil },
		"restore":      func(g *resourcelifecycle.ImageUse, _ string) (func(), error) { return g.Restore(), nil },
		"build":        func(g *resourcelifecycle.ImageUse, id string) (func(), error) { return g.UseImages(t.Context(), id) },
		"nobody holds": nil,
	} {
		t.Run(name, func(t *testing.T) {
			f, id := referenceFixture(t)
			p, gate := NewImageReferences(f, referenceBorrower), &resourcelifecycle.ImageUse{}
			if hold != nil {
				release, err := hold(gate, id)
				if err != nil {
					t.Fatal(err)
				}
				defer release()
			}
			// The state between two images: the first is secured, the gate is free.
			if _, err := p.Preserve(t.Context(), []resourcelifecycle.ImageReference{{Ref: id, Required: true}}); err != nil {
				t.Fatal(err)
			}
			_ = p.Reconcile(t.Context(), gate, unselected) // a busy gate is reported as an incomplete sweep
			if released := len(f.removed) != 0; released != (hold == nil) {
				t.Fatalf("released=%v", f.removed)
			}
		})
	}
}
