package chatbridge

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/crewship-ai/crewship/internal/conversation"
	"github.com/crewship-ai/crewship/internal/devcontainer"
	"github.com/crewship-ai/crewship/internal/dockerutil"
	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/ws"
)

type podmanBindRefusingContainer struct {
	scriptedContainer
	refuse bool
}

func (c *podmanBindRefusingContainer) EnsureCrewRuntime(ctx context.Context, cc provider.CrewConfig) (string, error) {
	if c.refuse {
		cc.ProvisionSink(devcontainer.ProvisionEvent{Step: devcontainer.ProvStepRuntimeUpgrade})
		return "", fmt.Errorf("cannot inspect /private/fixture/mount: %w", dockerutil.ErrPodmanBindViewUnavailable)
	}
	return c.scriptedContainer.EnsureCrewRuntime(ctx, cc)
}

func TestPodmanBindRefusalPersistsGuidanceAndResendsSavedMessage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const chat, author, message = "chat-bind-refusal", "user-1", "Check the total"
	resolver := &capResolver{info: baseInfo()}
	container := &podmanBindRefusingContainer{scriptedContainer: scriptedContainer{agentOutput: claudeSuccessOutput(0)}, refuse: true}
	b := testBridgeWithContainer(t, resolver, container)
	var liveNotice string
	err := b.HandleChatMessage(ctx, author, chat, message, func(event ws.ChatEvent) {
		if meta, ok := event.Metadata.(map[string]any); event.Type == "error" && ok && meta["code"] == "runtime_update_pending" {
			liveNotice = event.Content
		}
	})
	var kept *ws.MessageNotRun
	if !errors.Is(err, dockerutil.ErrPodmanBindViewUnavailable) || !errors.As(err, &kept) || kept.MessageID == "" {
		t.Fatalf("want a typed refusal with the saved message ID, got %v", err)
	}
	if !strings.Contains(liveNotice, "storage mounts in Podman") ||
		!strings.Contains(liveNotice, "Reference "+kept.MessageID+".") ||
		strings.Contains(liveNotice, "/private/fixture/mount") {
		t.Fatalf("unexpected live notice %q", liveNotice)
	}
	history, err := b.convStore.Read(ctx, chat, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 2 || history[0].ID != kept.MessageID || history[0].Content != message ||
		history[1].ID != "notrun-"+kept.MessageID || history[1].Content != liveNotice ||
		len(history[1].Parts) != 1 || history[1].Parts[0].Content != liveNotice {
		t.Fatalf("history must retain the saved message and the same safe notice: %+v", history)
	}

	container.refuse = false
	opt := ws.ChatMessageOption{Metadata: map[string]any{ResendOfMetadataKey: history[0].ID}}
	if err := b.HandleChatMessage(ctx, author, chat, "Do not replace the original", func(ws.ChatEvent) {}, opt); err != nil {
		t.Fatalf("send again from saved history: %v", err)
	}
	if err := b.HandleChatMessage(ctx, author, chat, message, func(ws.ChatEvent) {}, opt); !errors.Is(err, ErrResendUnavailable) {
		t.Fatalf("answered message must refuse a second replay: %v", err)
	}
	if len(resolver.triggerMessageIDs) != 1 || resolver.triggerMessageIDs[0] != kept.MessageID {
		t.Fatalf("run must use the original trigger: %v", resolver.triggerMessageIDs)
	}
	history, err = b.convStore.Read(ctx, chat, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 3 || history[0].Role != conversation.RoleUser || history[0].ID != kept.MessageID ||
		history[1].ID != "notrun-"+kept.MessageID || history[2].Role != conversation.RoleAssistant {
		t.Fatalf("wanted one original, one deterministic note, one reply: %+v", history)
	}
}

// legacyVolumeContainer passes the cached-image gate (present) then fails
// EnsureCrewRuntime with the real legacy-volume migration error — the exact
// cause the generic "failed to start agent container" message hides.
type legacyVolumeContainer struct {
	failContainer
	raw string
}

func (c *legacyVolumeContainer) ImagePresentLocally(_ context.Context, _ string) (bool, error) {
	return true, nil
}
func (c *legacyVolumeContainer) EnsureCrewRuntime(_ context.Context, _ provider.CrewConfig) (string, error) {
	return "", fmt.Errorf("%s", c.raw)
}

// The masked-error bug: every EnsureCrewRuntime failure streamed the same
// opaque "failed to start agent container" while the real cause went only to
// logs. A legacy-volume conflict (the common cause) must reach the user with a
// classified, actionable message and a machine-readable code — the returned
// error still wraps the raw cause for logs/run record. RED on main (Content is
// the bare generic string; no Metadata code).
func TestContainerStartError_SurfacesCause(t *testing.T) {
	t.Parallel()
	raw := `C1 migration of legacy slug-scoped volume "old" into "new" failed at /data: disk full; the legacy volume was NOT removed`
	resolver := &mockResolver{info: cacheMissingInfo("crewship-cache:present")}
	b := testBridgeWithContainer(t, resolver, &legacyVolumeContainer{raw: raw})

	var events []ws.ChatEvent
	streamFn := func(e ws.ChatEvent) { events = append(events, e) }

	err := b.HandleChatMessage(context.Background(), "user-1", "sess-1", "hello", streamFn)
	if err == nil || !strings.Contains(err.Error(), "ensure team runtime") {
		t.Fatalf("returned error must still wrap the raw cause for logs; got %v", err)
	}

	var errEvent *ws.ChatEvent
	for i := range events {
		if events[i].Type == "error" {
			errEvent = &events[i]
		}
	}
	if errEvent == nil {
		t.Fatalf("expected a streamed error event; got %+v", events)
	}
	// It must NOT be the opaque generic string, and must name the cause.
	if errEvent.Content == "failed to start agent container" {
		t.Errorf("error event still shows the opaque generic message: %q", errEvent.Content)
	}
	if !strings.Contains(strings.ToLower(errEvent.Content), "volume") {
		t.Errorf("error event should name the legacy-volume cause, got %q", errEvent.Content)
	}
	// A machine-readable code lets the UI/agent branch on the cause.
	md, ok := errEvent.Metadata.(map[string]any)
	if !ok {
		t.Fatalf("error event should carry structured Metadata, got %T", errEvent.Metadata)
	}
	if md["code"] != "legacy_volume_conflict" {
		t.Errorf("error code = %v, want legacy_volume_conflict", md["code"])
	}
	// The raw daemon text must NOT leak verbatim into the user stream.
	if strings.Contains(errEvent.Content, "disk full") {
		t.Errorf("raw daemon detail leaked into user stream: %q", errEvent.Content)
	}
}

// A cause we can't classify falls back to the internal code with a safe message
// (never the raw text, never a false specific cause).
func TestContainerStartError_UnknownCauseIsInternal(t *testing.T) {
	t.Parallel()
	resolver := &mockResolver{info: cacheMissingInfo("crewship-cache:present")}
	b := testBridgeWithContainer(t, resolver, &legacyVolumeContainer{raw: "some unmapped daemon failure xyzzy"})

	var events []ws.ChatEvent
	streamFn := func(e ws.ChatEvent) { events = append(events, e) }
	_ = b.HandleChatMessage(context.Background(), "user-1", "sess-1", "hi", streamFn)

	var errEvent *ws.ChatEvent
	for i := range events {
		if events[i].Type == "error" {
			errEvent = &events[i]
		}
	}
	if errEvent == nil {
		t.Fatalf("expected a streamed error event; got %+v", events)
	}
	if strings.Contains(errEvent.Content, "xyzzy") {
		t.Errorf("raw text leaked for unknown cause: %q", errEvent.Content)
	}
	md, _ := errEvent.Metadata.(map[string]any)
	if md["code"] != "internal" {
		t.Errorf("unknown cause code = %v, want internal", md["code"])
	}
}

// invalidatingEnqueuer is a stubEnqueuer that also implements the optional
// imageCacheInvalidator capability, recording whether the bridge told it the
// daemon's image set disagrees with what the provisioner memoised.
type invalidatingEnqueuer struct {
	stubEnqueuer
	invalidated int
}

func (e *invalidatingEnqueuer) InvalidateImageCache() { e.invalidated++ }

// #2431: a crew container that fails to start because the daemon has no such
// image is the daemon saying the provisioner's memoised image list is wrong
// (an operator's `docker rmi` inside its 60 s TTL). The bridge must pass that
// on so the NEXT provision relists and rebuilds instead of reporting a cache
// hit against nothing. An unrelated start failure must not touch the cache —
// a spurious relist is cheap, but the signal should mean what it says.
func TestContainerStartError_ImageMissingInvalidatesProvisionerCache(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		raw  string
		want int
	}{
		{name: "provider's cached-image sentinel", raw: "ensure image: cached devcontainer image missing locally; crew needs reprovisioning: crewship-cache:abc", want: 1},
		{name: "daemon No such image on create", raw: "container create: Error response from daemon: No such image: crewship-cache:abc", want: 1},
		{name: "daemon no such object on start", raw: "container start: Error response from daemon: no such object: crewship-cache:abc", want: 1},
		{name: "unrelated start failure", raw: "container start: OCI runtime create failed: cgroup v1 not supported", want: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			info := cacheMissingInfo("crewship-cache:present")
			// Verified for the adapter, so the only reason to re-provision
			// would be the start failure itself.
			info.CachedRequirements = &devcontainer.AggregatedRequirements{AdapterBinaries: []string{"claude"}, AdapterReleasePolicy: devcontainer.AdapterReleasePolicy([]string{"claude"})}
			resolver := &mockResolver{info: info}
			b := testBridgeWithContainer(t, resolver, &legacyVolumeContainer{raw: tc.raw})
			enq := &invalidatingEnqueuer{}
			b.SetProvisioningEnqueuer(enq)

			err := b.HandleChatMessage(context.Background(), "user-1", "sess-1", "hello", func(ws.ChatEvent) {})
			if err == nil || !strings.Contains(err.Error(), "ensure team runtime") {
				t.Fatalf("expected the start failure to propagate, got %v", err)
			}
			if enq.invalidated != tc.want {
				t.Errorf("InvalidateImageCache called %d times, want %d", enq.invalidated, tc.want)
			}
		})
	}
}
