package apple

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/crewship-ai/crewship/internal/provider"
	"github.com/crewship-ai/crewship/internal/safepath"
)

// A crew cannot own a folder the server shares, and nothing is created for it.
func TestAppleEnsureCrewRuntime_RefusesSharedStorageFolder(t *testing.T) {
	for _, id := range []string{"conversations", "attachments", "Feature-Cache", "homes", ".memory-locks"} {
		fake := installFakeContainer(t, crewBody)
		base := t.TempDir()
		p := newTestProvider(Config{OutputBasePath: base})
		if _, err := p.EnsureCrewRuntime(context.Background(), provider.CrewConfig{ID: id, Slug: "eng"}); !errors.Is(err, safepath.ErrUnsafe) {
			t.Errorf("%q: err = %v, want safepath.ErrUnsafe", id, err)
		}
		if fake.hasCall(t, "create") {
			t.Errorf("%q: a container was created", id)
		}
		if entries, err := os.ReadDir(base); err != nil || len(entries) != 0 {
			t.Errorf("%q: storage has %d new entries, %v", id, len(entries), err)
		}
	}
}
